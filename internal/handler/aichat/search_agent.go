package aichat

// 本文件实现搜索草稿流程的 AgentQA 接入：条件生成不再裸调用对话模型，而是
// 与 normal 流（agent_turn.go）一样把 search agent 送入智能体引擎，使其关联的
// 知识库（如 wiki 中录入的字段查询说明）可通过 knowledge_search 工具参与字段
// 判断，系统提示词的 {{current_time}} 等占位符也由引擎侧统一渲染。
// searchDraftTranslator 复用 aiStreamTranslator 的进度事件映射，但把完成路径
// 换成搜索草稿语义：最终答案不向客户端流式输出，而是解析为搜索条件草稿，
// 硬校验后发出 search_draft / need_clarification 事件。
//
// 例外是「需要用户确认」的轮次：模型判定需求不充分（找不到字段、意图
// 不明确）时输出的是一段追问，没有任何可执行条件。此时不下发 search_draft
// ——前端只认事件类型，会把空草稿当可执行草稿校验并报错——而是与 normal
// 流一样把追问作为正文发出（answer_chunk + answer_done）。是否属于这种情况
// 由模型通过输出里的 needUserConfirm 标记表态，后端只读标记、不做文本猜测，
// 见 classifySearchTurn。

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// searchDraftDeps 汇聚搜索草稿完成路径所需的全部依赖：生成条件所依据的
// 结构化上下文，以及输出契约违约时做纠正重试所需的智能体与提示词材料。
type searchDraftDeps struct {
	h               *AIChatHandler
	agent           *types.CustomAgent // 已应用 ai_chat.model_id 覆盖的 search agent
	message         string             // 用户原始请求（纠正重试的提示词材料）
	page            *AIPageContext
	searchFields    []AISearchField
	searchBody      json.RawMessage
	itemData        json.RawMessage // 页面数据载荷，不限于 singleData（largeTable 可为表格数据）
	additionalItems json.RawMessage // 额外资讯（与 itemdata 同级的补充数据，数组或 JSON）
	rules           *AIConditionRules
	lang            string
}

// 纠正重试指令。search agent 的最终输出是提示词约定的 JSON 契约，模型偶发
// 违约（漏必填字段、漏表态标记）。纠正重试把「原提示词 + 违约输出 + 一句
// 点明问题的指令」回传给模型再生成一次：指令只陈述违约事实和期望格式，
// 不替模型做任何业务判断——这一轮是追问还是清空筛选、条件怎么写，仍由
// 模型依据原提示词和用户请求决定。
const (
	// repairMissingMessageInstruction 用于 message 缺失：message 是输出契约的
	// 必填字段，缺了它前端拿不到面向用户的说明。
	repairMissingMessageInstruction = "你上一次的输出缺少必需的 message 字段。请严格按系统提示词定义的输出格式重新输出完整 JSON（必须包含 message），只输出一个纯 JSON 对象，禁止解释文字。"
	// repairNeedUserConfirmInstruction 用于模型没有表态的空草稿（见
	// classifySearchTurn 的 searchTurnUndeclared）。指令把两种合法结局都
	// 列出来让模型二选一，并要求写上 needUserConfirm，避免它再次原样输出。
	repairNeedUserConfirmInstruction = "你上一次的输出既没有 needUserConfirm 标记，也没有任何搜索条件（conditions 为空且 searchBody.filters 为空），无法判断这一轮该如何结束。请重新输出完整 JSON，并带上布尔字段 needUserConfirm：如果需要用户确认或补充信息后才能生成条件（例如找不到对应字段、需求不明确），needUserConfirm 写 true，message 写给用户的追问，conditions 与 searchBody.filters 留空；如果是可直接执行的结果（包括用户要求清空、刷新筛选或查看全部），needUserConfirm 写 false。只输出一个纯 JSON 对象，禁止解释文字。"
)

// repair 在模型输出违反输出契约时（缺少必填的 message、漏写 needUserConfirm），
// 把原提示词与违约输出一并回传给模型做一次纠正重试，返回纠正后的解析结果
// 和模型原文。调用方用原文替换落库内容，保证落库的与实际下发的一致
// （多轮 refinement 读取的是落库内容）。instruction 点明本次违约的事实与
// 期望格式。文案措辞仍完全由提示词决定。裸调用没有引擎侧渲染，系统提示词
// 先手动过一遍占位符（current_time 等）。
func (d *searchDraftDeps) repair(ctx context.Context, badOutput, instruction string) (*AISearchResult, string, error) {
	chatModel, err := d.h.modelService.GetChatModel(ctx, d.agent.Config.ModelID)
	if err != nil {
		return nil, "", err
	}
	systemPrompt := types.RenderPromptPlaceholders(d.agent.Config.SystemPrompt, types.PlaceholderValues{
		"language": d.lang,
	})
	userContent := buildSearchPrompt(d.message, d.page, d.searchFields, d.itemData, d.additionalItems, d.rules, d.lang)
	resp, err := chatModel.Chat(ctx, []chat.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userContent},
		{Role: "assistant", Content: badOutput},
		{Role: "user", Content: instruction},
	}, &chat.ChatOptions{Temperature: 0.1})
	if err != nil {
		return nil, "", err
	}
	result, err := parseSearchResult(resp.Content)
	if err != nil {
		return nil, resp.Content, err
	}
	return result, resp.Content, nil
}

// suggestQuestions 基于会话基础数据与当前对话生成推荐问题。推荐问题是可选的
// 增量内容：推荐智能体解析失败或生成失败都返回 nil，不影响本轮的终止事件。
func (d *searchDraftDeps) suggestQuestions(ctx context.Context, conversation string) []AISuggestionItem {
	recommendAgent, err := d.h.resolveRecommendAgent(ctx)
	if err != nil {
		return nil
	}
	suggestions, err := d.h.generateRecommendQuestions(ctx, recommendAgent, d.page, d.searchFields, d.searchBody, d.itemData, d.additionalItems, conversation)
	if err != nil {
		return nil
	}
	return suggestions
}

// searchDraftTranslator 订阅智能体 EventBus：进度事件复用 normal 流的 SSE
// 映射（思考/工具调用/工具结果/引用，前端可见 search agent 检索 wiki 的过程），
// 最终答案仅本地累积，完成时走搜索草稿的解析/校验/事件输出。
type searchDraftTranslator struct {
	*aiStreamTranslator
	deps *searchDraftDeps
}

func newSearchDraftTranslator(
	base *aiStreamTranslator,
	deps *searchDraftDeps,
) *searchDraftTranslator {
	return &searchDraftTranslator{aiStreamTranslator: base, deps: deps}
}

// subscribe 注册搜索草稿流程的事件映射：进度事件复用 subscribeProgress，
// final answer 只累积不流式输出，complete 时落库助手消息并发出
// search_draft / need_clarification 终止事件；模型表态需要用户确认的轮次
// 改为正文完结（answer_chunk + answer_done）。
func (t *searchDraftTranslator) subscribe(bus *event.EventBus) {
	t.subscribeProgress(bus)

	bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentFinalAnswerData)
		if !ok {
			return nil
		}
		if data.Content != "" {
			t.mu.Lock()
			t.final.WriteString(data.Content)
			t.mu.Unlock()
		}
		return nil
	})

	bus.On(event.EventAgentComplete, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentCompleteData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		final := t.final.String()
		t.mu.Unlock()
		if final == "" {
			final = data.FinalAnswer
		}
		logger.Infof(ctx, "[ai-chat] search draft model output: %s", final)

		// 智能体模式下知识引用通过 AgentCompleteData.KnowledgeRefs 提供，
		// 与独立 EventAgentReferences 事件累积的引用合并。
		var knowledgeRefs []*types.SearchResult
		for _, ref := range data.KnowledgeRefs {
			if sr, ok := ref.(*types.SearchResult); ok {
				knowledgeRefs = append(knowledgeRefs, sr)
			}
		}
		if len(knowledgeRefs) == 0 {
			t.mu.Lock()
			knowledgeRefs = append([]*types.SearchResult(nil), t.refs...)
			t.mu.Unlock()
		}

		// 契约校验一：message 是输出格式的必填字段，缺失时回传违约输出做一次
		// 纠正重试，仍缺失则按契约违约报错。重试成功后落库内容同步换成纠正后
		// 的原文，保证落库的与实际下发的一致。
		result, parseErr := parseSearchResult(final)
		if parseErr == nil && strings.TrimSpace(result.Message) == "" {
			repaired, repairedContent, repairErr := t.deps.repair(ctx, final, repairMissingMessageInstruction)
			if repairErr == nil {
				result, parseErr, final = repaired, nil, repairedContent
			} else {
				logger.Warnf(ctx, "[ai-chat] search draft repair failed: %v", repairErr)
			}
		}

		// 契约校验二：模型必须对本轮「如何结束」表态。追问与「清空筛选」的
		// 输出形态完全一样（conditions 为空、filters 为空），唯一区别是
		// needUserConfirm 标记。模型漏写标记时后端既无从区分，也不该去解析
		// 用户原话，所以回炉一次让它补上表态（详见 classifySearchTurn）。
		//
		// 重试后仍未表态：按契约「未标记即可执行」处理。模型已被明确问过
		// 一次，仍坚持输出不带标记的结果，后端尊重这个结果：不再追问，也
		// 不用关键词解析用户原话来兜底——那等于替模型猜测意图。此时若实际
		// 是追问，前端会像改动前一样收到空草稿；这是模型连续两次违约才会
		// 走到的退化路径。
		//
		// 变量名用 answerAsText 而不是 needConfirm：下方 search_draft 事件里
		// 已有一个同名的事件字段 needConfirm（固定为 true，只控制前端是否
		// 展示确认），两者含义不同，避免混淆。
		answerAsText := false
		if parseErr == nil {
			if classifySearchTurn(result) == searchTurnUndeclared {
				repaired, repairedContent, repairErr := t.deps.repair(ctx, final, repairNeedUserConfirmInstruction)
				switch {
				case repairErr != nil:
					logger.Warnf(ctx, "[ai-chat] search draft needUserConfirm repair failed: %v", repairErr)
				case strings.TrimSpace(repaired.Message) != "":
					result, final = repaired, repairedContent
				default:
					logger.Warnf(ctx, "[ai-chat] search draft needUserConfirm repair output missing message, keeping original")
				}
			}
			answerAsText = classifySearchTurn(result) == searchTurnNeedConfirm
		}

		// 落库助手消息：可执行草稿存条件 JSON，多轮 refinement（如「改成去年」）
		// 可基于历史条件继续；追问轮存正文文本，与 normal 流一致——历史接口
		// 回放时它就是一条普通文字消息，不会被误渲染成条件卡片。
		content := final
		if answerAsText {
			content = result.Message
		}
		updateCtx := context.WithValue(context.WithoutCancel(ctx), types.TenantIDContextKey, t.tenantID)
		t.asstMsg.Content = content
		t.asstMsg.KnowledgeReferences = types.References(knowledgeRefs)
		if steps, ok := data.AgentSteps.([]types.AgentStep); ok {
			t.asstMsg.AgentSteps = agenttools.SanitizeAgentStepsForStorage(steps)
		}
		t.asstMsg.IsCompleted = true
		t.asstMsg.UpdatedAt = time.Now()
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist assistant message %s: %v", t.asstMsg.ID, err)
		}

		if parseErr != nil {
			t.write(AIEventError, "model output is not valid JSON: "+parseErr.Error(), true, nil)
			t.close()
			return nil
		}
		if strings.TrimSpace(result.Message) == "" {
			t.write(AIEventError, "model output missing required message field", true, nil)
			t.close()
			return nil
		}

		// 需用户确认：按普通正文完结，不下发 search_draft。前端只认事件类型，
		// 收到 search_draft 就当可执行草稿去校验，而追问轮没有任何条件，校验
		// 必然失败，用户看到的只会是「Invalid search draft」而不是模型的追问。
		// 改走正文后，追问像普通问答一样流式给出，用户直接回复即可继续。
		//
		// 事件序列与 normal 流一致：answer_chunk（追问正文）→ answer_done →
		// suggestions（推荐问题，可选）。不写 ai_chat_payload：该列只用于回放
		// 结构化终止事件（条件卡片、签核草案等），追问轮没有结构化载荷。
		if answerAsText {
			logger.Infof(ctx, "[ai-chat] search draft needs user confirmation, answering as text: error=%q", result.Error)
			t.write(AIEventAnswerChunk, result.Message, false, nil)
			t.writeAnswerDone()
			if t.c.Request.Context().Err() == nil {
				if suggestions := t.deps.suggestQuestions(ctx, t.deps.message+"\n\n"+result.Message); len(suggestions) > 0 {
					t.writeSuggestions(suggestions)
				}
			}
			t.close()
			return nil
		}

		// 硬校验：字段/操作符/枚举值不合法则要求澄清，而不是直接返回不可用的草稿。
		// 事件需携带 unmatched 字段，直接构造完整 AIEvent 而非走 write（同样持写锁）。
		if unmatched := validateSearchResult(result, t.deps.searchFields, t.deps.rules); len(unmatched) > 0 {
			if t.c.Request.Context().Err() != nil {
				t.close()
				return nil
			}
			t.writeMu.Lock()
			t.h.writeEvent(t.c, AIEvent{
				Version:        t.req.Version,
				Type:           AIEventNeedClarification,
				ConversationID: t.req.ConversationID,
				RequestID:      t.req.RequestID,
				ActionID:       t.req.ActionID,
				Message:        "部分条件无法匹配，请确认或手动调整。",
				Unmatched:      unmatched,
			})
			t.writeMu.Unlock()
			t.close()
			return nil
		}

		// 同时基于会话数据和查询生成推荐问题。
		suggestions := t.deps.suggestQuestions(ctx, t.deps.message)

		// 终止事件结构化载荷落库（含推荐问题），内容与 search_draft 事件
		// 一致，供官方历史接口回放条件卡片。这里在首次落库后再补一次更新，
		// 保证契约违约、追问（正文完结）、澄清等提前返回路径不会携带不可用
		// 草稿的载荷。
		t.asstMsg.AIStructuredPayload = marshalAIChatEventPayload(&AIChatEventPayload{
			Intent:      string(IntentSearch),
			EventType:   AIEventSearchDraft,
			Conditions:  result.Conditions,
			SearchBody:  result.SearchBody,
			Suggestions: suggestions,
		})
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist ai chat payload for message %s: %v", t.asstMsg.ID, err)
		}

		needConfirm := true
		if t.c.Request.Context().Err() != nil {
			t.close()
			return nil
		}
		t.writeMu.Lock()
		t.h.writeEvent(t.c, AIEvent{
			Version:        t.req.Version,
			Type:           AIEventSearchDraft,
			ConversationID: t.req.ConversationID,
			RequestID:      t.req.RequestID,
			ActionID:       t.req.ActionID,
			Message:        result.Message,
			Conditions:     result.Conditions,
			SearchBody:     result.SearchBody,
			NeedConfirm:    &needConfirm,
			Suggestions:    suggestions,
		})
		t.writeMu.Unlock()
		t.close()
		return nil
	})

	bus.On(event.EventError, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.ErrorData)
		if !ok {
			return nil
		}
		t.write(AIEventError, data.Error, true, map[string]interface{}{"stage": data.Stage})
		t.close()
		return nil
	})
}

// buildSearchMetadata 组装条件生成的结构化上下文。AgentQA 会把 Metadata 以
// [用户提供的结构化上下文] 追加到智能体查询之后（与 normal 流的
// buildAIMetadata 注入方式一致）。任务指令与输出契约由 search agent 自己的
// system_prompt 定义，代码不注入任务文案，避免与提示词形成双份契约。
// itemdata 不限于 singleData（largeTable 也可携带表格数据），与 normal 流一致
// 注入，供字段判断参考真实数据；additionalItems（额外资讯，数组或 JSON）同级
// 注入，供条件生成参考补充信息。
// dateContext 优先取前端两阶段路径的 conditionRules；快捷路径（start 已带
// searchFields）没有规则时由服务端用当前日期合成，search agent 的日期换算
// 规则（以 dateContext.currentDate 为基准）因此始终可用。
func buildSearchMetadata(
	page *AIPageContext,
	searchFields []AISearchField,
	searchBody json.RawMessage,
	itemData json.RawMessage,
	additionalItems json.RawMessage,
	rules *AIConditionRules,
) types.JSON {
	payload := struct {
		Page            *AIPageContext  `json:"page,omitempty"`
		SearchFields    []AISearchField `json:"searchFields,omitempty"`
		SearchBody      json.RawMessage `json:"searchBody,omitempty"`
		ItemData        json.RawMessage `json:"itemdata,omitempty"`
		AdditionalItems json.RawMessage `json:"additionalItems,omitempty"`
		DateContext     *AIDateContext  `json:"dateContext,omitempty"`
	}{
		Page:            page,
		SearchFields:    searchFields,
		SearchBody:      searchBody,
		ItemData:        itemData,
		AdditionalItems: additionalItems,
	}
	if rules != nil && rules.DateContext.CurrentDate != "" {
		payload.DateContext = &rules.DateContext
	} else {
		payload.DateContext = &AIDateContext{
			CurrentDate: time.Now().Format("2006-01-02"),
			Timezone:    time.Local.String(),
			ValueFormat: "YYYY-MM-DD",
		}
	}
	b, _ := json.Marshal(payload)
	return types.JSON(b)
}
