package aichat

// 本文件实现 project_approval_search 意图（项目任务筛选）的处理：在
// projectApproval 页面，用户要求按条件查找/列出项目任务时，由专用项目任务
// 筛选智能体经 AgentQA 在前端提供的 approvalTaskIndex（完整任务摘要索引）中
// 筛选：思考/工具调用/工具结果等进度事件实时流式输出，最终答案只产出
// activityId 绑定（项目任务以活动为粒度）；后端校验绑定后发出单条
// project_approval_task_selection 终止事件（projectSelectedTasks 只含任务绑定）。
//
// 该流程不生成回报草案：像「帮我汇报所有ECO项目任务」这类先找后汇报的批量
// 指令只返回匹配任务，实际汇报仍由用户在前端确认添加后走 project_approval
// 流程。筛选规则（默认状态、时间/类型/状态口径、输出契约）由项目任务筛选
// 智能体的 system_prompt 承载，参考全文见 PROJECT_APPROVAL_SEARCH_PROMPT.md。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// ProjectTaskRef 是模型输出的项目任务引用。模型只产出 activityId 绑定，完整
// 任务条目由后端按绑定从 approvalTaskIndex 组装，避免模型改写任务字段或
// 编造任务。activityId 使用 flexibleString 容错解析（见
// project_approval_types.go），序列化时始终输出字符串。
type ProjectTaskRef struct {
	ActivityID flexibleString `json:"activityId"`
}

// projectTaskSearchOutput 是 project_approval_search 智能体的输出契约：message
// 是给用户的正文说明，tasks 是匹配到的任务绑定（0..N）。
type projectTaskSearchOutput struct {
	Message string           `json:"message"`
	Tasks   []ProjectTaskRef `json:"tasks"`
}

// projectTaskIndexEntry 是任务索引中的一条任务绑定。筛选结果只下发
// activityId，不再需要保留原始索引条目。
type projectTaskIndexEntry struct {
	activityID string
}

// parseProjectTaskIndex 把前端提供的任务摘要索引解析为可校验的条目列表。
// 单条缺少 activityId 的脏数据跳过（无法参与筛选与前端添加），
// 非数组或非对象属于协议数据错误，直接返回错误。
func parseProjectTaskIndex(raw json.RawMessage) ([]projectTaskIndexEntry, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("approvalTaskIndex is not an array: %w", err)
	}
	entries := make([]projectTaskIndexEntry, 0, len(items))
	for i, item := range items {
		var ref ProjectTaskRef
		if err := json.Unmarshal(item, &ref); err != nil {
			return nil, fmt.Errorf("approvalTaskIndex[%d] is not an object: %w", i, err)
		}
		if ref.ActivityID == "" {
			continue
		}
		entries = append(entries, projectTaskIndexEntry{activityID: string(ref.ActivityID)})
	}
	return entries, nil
}

// parseProjectTaskSearchOutput 提取并解析模型输出的 JSON envelope（复用搜索
// 流的 JSON 对象提取，容忍代码块围栏等前后缀）。
func parseProjectTaskSearchOutput(content string) (*projectTaskSearchOutput, error) {
	jsonStr := extractJSONObject(content)
	var out projectTaskSearchOutput
	if err := json.Unmarshal([]byte(jsonStr), &out); err != nil {
		return nil, fmt.Errorf("decode project task search output JSON: %w", err)
	}
	return &out, nil
}

// selectProjectTasks 校验并去重模型返回的任务绑定：绑定必须匹配索引中的
// activityId；重复绑定只保留首次出现；索引中不存在的绑定计入 problems，由
// 调用方做一次纠正重试。返回值是可直接下发给前端的 projectSelectedTasks
// 绑定数组（只含 activityId），保持模型返回的顺序（提示词约定按日期排序）。
func selectProjectTasks(refs []ProjectTaskRef, entries []projectTaskIndexEntry) ([]ProjectTaskRef, []string) {
	index := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		index[e.activityID] = struct{}{}
	}
	selected := make([]ProjectTaskRef, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	var problems []string
	for i, ref := range refs {
		ref.ActivityID = flexibleString(strings.TrimSpace(string(ref.ActivityID)))
		if ref.ActivityID == "" {
			problems = append(problems, fmt.Sprintf("第 %d 条任务缺少 activityId", i+1))
			continue
		}
		if _, ok := index[string(ref.ActivityID)]; !ok {
			problems = append(problems, fmt.Sprintf(
				"第 %d 条任务不在 approvalTaskIndex 中：activityId=%s", i+1, ref.ActivityID))
			continue
		}
		if _, dup := seen[string(ref.ActivityID)]; dup {
			continue
		}
		seen[string(ref.ActivityID)] = struct{}{}
		selected = append(selected, ref)
	}
	return selected, problems
}

// validateProjectTaskSearchOutput 汇总一次模型输出的全部契约问题：正文缺失、
// 任务引用不在索引中。空切片表示可用。
func validateProjectTaskSearchOutput(out *projectTaskSearchOutput, entries []projectTaskIndexEntry) []string {
	if out == nil {
		return []string{"输出为空"}
	}
	var problems []string
	if strings.TrimSpace(out.Message) == "" {
		problems = append(problems, "缺少必需的 message 字段（给用户的正文说明）")
	}
	if _, refProblems := selectProjectTasks(out.Tasks, entries); len(refProblems) > 0 {
		problems = append(problems, refProblems...)
	}
	return problems
}

// parseAndValidateProjectTaskSearch 解析并校验模型输出；解析失败与契约违约
// 都返回非空 problems，交由调用方决定是否纠正重试。
func parseAndValidateProjectTaskSearch(
	content string,
	entries []projectTaskIndexEntry,
) (*projectTaskSearchOutput, []string) {
	out, err := parseProjectTaskSearchOutput(content)
	if err != nil {
		return nil, []string{"输出不是合法的 JSON envelope：" + err.Error()}
	}
	return out, validateProjectTaskSearchOutput(out, entries)
}

// repairProjectTaskSearchOutput 在模型输出违反契约（非 JSON、缺正文、绑定
// 不在索引中）时，把原提示词、违约输出与违约说明一并回传模型做一次纠正重试。
// 裸调用没有引擎侧渲染，系统提示词先手动过一遍占位符（current_time 等）。
func repairProjectTaskSearchOutput(
	ctx context.Context,
	chatModel chat.Chat,
	systemPrompt string,
	userContent string,
	badOutput string,
	problems []string,
) (*projectTaskSearchOutput, error) {
	var sb strings.Builder
	sb.WriteString("你上一次的输出违反了输出契约：\n")
	for i, p := range problems {
		sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, p))
	}
	sb.WriteString("请严格按系统提示词定义的输出格式重新输出完整 JSON（必须包含 message；")
	sb.WriteString("tasks 只能包含 approvalTaskIndex 中真实存在的 activityId，没有匹配时返回空数组）。")
	sb.WriteString("只输出一个纯 JSON 对象，禁止解释文字。")
	resp, err := chatModel.Chat(ctx, []chat.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userContent},
		{Role: "assistant", Content: badOutput},
		{Role: "user", Content: sb.String()},
	}, &chat.ChatOptions{Temperature: 0.1})
	if err != nil {
		return nil, err
	}
	return parseProjectTaskSearchOutput(resp.Content)
}

// buildProjectTaskSearchMetadata 组装项目任务筛选的结构化上下文：页面、完整
// 任务索引、额外资讯与日期基准。筛选规则与输出契约由项目任务筛选智能体的
// system_prompt 定义，代码只注入数据事实。
//
// 这里刻意不注入 itemData：项目任务筛选只需要索引里的名称/状态/日期字段，
// 完整卡片与详情可能非常大；筛选结果由前端按 activityId 定位。
func buildProjectTaskSearchMetadata(
	page *AIPageContext,
	approvalTaskIndex json.RawMessage,
	additionalItems json.RawMessage,
) types.JSON {
	payload := struct {
		Page              *AIPageContext  `json:"page,omitempty"`
		ApprovalTaskIndex json.RawMessage `json:"approvalTaskIndex,omitempty"`
		AdditionalItems   json.RawMessage `json:"additionalItems,omitempty"`
		DateContext       AIDateContext   `json:"dateContext"`
		DefaultTaskStatus string          `json:"defaultTaskStatus"`
	}{
		Page:              page,
		ApprovalTaskIndex: approvalTaskIndex,
		AdditionalItems:   additionalItems,
		DateContext: AIDateContext{
			CurrentDate:       time.Now().Format("2006-01-02"),
			Timezone:          time.Local.String(),
			RelativeMonthMode: "calendar_month",
			ValueFormat:       "YYYY-MM-DD",
		},
		DefaultTaskStatus: "未回报",
	}
	b, _ := json.Marshal(payload)
	return types.JSON(b)
}

// buildProjectTaskSearchPrompt 组装用户侧上下文（与主路径 Metadata 注入的
// 内容一致），供模型调用与纠正重试共用。
func buildProjectTaskSearchPrompt(message string, metadata types.JSON, lang string) string {
	var sb strings.Builder
	sb.WriteString("[用户提供的结构化上下文]\n")
	sb.WriteString(string(metadata))
	sb.WriteString("\n\n用户请求：" + message)
	sb.WriteString("\n\n[回复语言：" + lang + "]")
	return sb.String()
}

// persistProjectApprovalSearchReply 落库任务筛选轮的助手消息。只存正文纯文本，
// 不存 envelope JSON（同签核任务筛选流，避免 normal 意图模仿 JSON 输出）。
func (h *AIChatHandler) persistProjectApprovalSearchReply(
	ctx context.Context,
	session *types.Session,
	req *AIChatRequest,
	agent *types.CustomAgent,
	message string,
	modelID string,
) {
	if session == nil || agent == nil {
		return
	}
	if modelID == "" {
		modelID = agent.Config.ModelID
	}
	persistCtx := context.WithValue(context.WithoutCancel(ctx), types.TenantIDContextKey, session.TenantID)
	if _, err := h.messageService.CreateMessage(persistCtx, &types.Message{
		SessionID:     session.ID,
		Role:          "assistant",
		Content:       message,
		RequestID:     req.RequestID,
		IsCompleted:   true,
		CreatedAt:     time.Now(),
		AgentID:       agent.ID,
		AgentTenantID: agent.TenantID,
		ModelID:       modelID,
	}); err != nil {
		logger.Warnf(ctx, "failed to persist project task search reply: %v", err)
	}
}

// applyProjectApprovalSearchModel 返回应用了请求 model_id 的筛选智能体副本。
// 优先级：请求体 model_id（须为可用的 KnowledgeQA 模型）> 智能体自身模型
// > ai_chat.model_id。非法请求值记日志并回退，不中断请求。
func (h *AIChatHandler) applyProjectApprovalSearchModel(
	ctx context.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
) *types.CustomAgent {
	if agent == nil {
		return nil
	}
	modelID := strings.TrimSpace(agent.Config.ModelID)
	if mid := strings.TrimSpace(req.ModelID); mid != "" {
		if h.isKnowledgeQAModel(ctx, mid) {
			modelID = mid
		} else {
			logger.Warnf(ctx, "AI chat requested model_id %q is not a usable KnowledgeQA model; falling back", mid)
		}
	}
	if modelID == "" && h.config != nil && h.config.AIChat != nil {
		modelID = strings.TrimSpace(h.config.AIChat.ModelID)
	}
	if modelID == "" || modelID == strings.TrimSpace(agent.Config.ModelID) {
		return agent
	}
	clone := *agent
	clone.Config.ModelID = modelID
	return &clone
}

// projectTaskSelectionDeps 汇聚任务筛选完成路径所需的依赖：纠正重试所需的
// 智能体与提示词材料，以及绑定校验所需的任务索引。
type projectTaskSelectionDeps struct {
	h               *AIChatHandler
	agent           *types.CustomAgent // 已应用请求 model_id 覆盖的筛选智能体
	message         string             // 用户原始请求（纠正重试的提示词材料）
	metadata        types.JSON         // 主路径注入的结构化上下文（重试复用）
	lang            string
	page            *AIPageContext
	itemData        json.RawMessage // 推荐问题上下文
	additionalItems json.RawMessage // 额外资讯（推荐问题上下文）
	entries         []projectTaskIndexEntry
}

// repair 在模型输出违反契约时，把原提示词、违约输出与违约说明一并回传
// 模型做一次纠正重试。裸调用没有引擎侧渲染，系统提示词先手动过一遍占位符。
func (d *projectTaskSelectionDeps) repair(
	ctx context.Context,
	badOutput string,
	problems []string,
) (*projectTaskSearchOutput, error) {
	chatModel, err := d.h.modelService.GetChatModel(ctx, d.agent.Config.ModelID)
	if err != nil {
		return nil, err
	}
	systemPrompt := types.RenderPromptPlaceholders(d.agent.Config.SystemPrompt, types.PlaceholderValues{
		"language": d.lang,
	})
	userContent := buildProjectTaskSearchPrompt(d.message, d.metadata, d.lang)
	return repairProjectTaskSearchOutput(ctx, chatModel, systemPrompt, userContent, badOutput, problems)
}

// projectTaskSelectionTranslator 订阅 AgentQA 事件总线：进度事件（思考/工具
// 调用/工具结果/引用）复用 normal 流的 SSE 映射，最终答案解析为任务筛选
// envelope，校验后发出单条 project_approval_task_selection 终止事件。
type projectTaskSelectionTranslator struct {
	*aiStreamTranslator
	deps *projectTaskSelectionDeps
}

func newProjectTaskSelectionTranslator(
	base *aiStreamTranslator,
	deps *projectTaskSelectionDeps,
) *projectTaskSelectionTranslator {
	return &projectTaskSelectionTranslator{aiStreamTranslator: base, deps: deps}
}

// subscribe 注册任务筛选完成路径的事件映射：进度事件实时流式输出；最终答案
// 只本地累积，完成时解析/校验/组装，发出单条 project_approval_task_selection
// 事件。
func (t *projectTaskSelectionTranslator) subscribe(bus *event.EventBus) {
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
		logger.Infof(ctx, "[ai-chat] project task selection model output: %s", final)

		// 契约校验：可解析、正文非空、任务绑定都能在索引中找到。违约时回传
		// 违约输出做一次纠正重试，仍违约则按契约违约报错。
		result, problems := parseAndValidateProjectTaskSearch(final, t.deps.entries)
		if len(problems) > 0 {
			repaired, repairErr := t.deps.repair(ctx, final, problems)
			if repairErr != nil {
				logger.Warnf(ctx, "[ai-chat] project task selection repair failed: %v", repairErr)
			} else if repairedProblems := validateProjectTaskSearchOutput(repaired, t.deps.entries); len(repairedProblems) == 0 {
				result = repaired
				problems = nil
			} else {
				problems = repairedProblems
			}
		}

		// 落库助手消息：成功时只存正文纯文本（避免 normal 意图模仿 envelope
		// JSON）；违约时保留原始输出便于排查。
		persisted := final
		if len(problems) == 0 {
			persisted = result.Message
		}
		updateCtx := context.WithValue(context.WithoutCancel(ctx), types.TenantIDContextKey, t.tenantID)
		t.asstMsg.Content = persisted
		if steps, ok := data.AgentSteps.([]types.AgentStep); ok {
			t.asstMsg.AgentSteps = agenttools.SanitizeAgentStepsForStorage(steps)
		}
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
		t.asstMsg.KnowledgeReferences = types.References(knowledgeRefs)
		t.asstMsg.IsCompleted = true
		t.asstMsg.UpdatedAt = time.Now()
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist assistant message %s: %v", t.asstMsg.ID, err)
		}

		if len(problems) > 0 {
			msg := "project task selection output violates the contract: " + strings.Join(problems, "；")
			if t.c.Request.Context().Err() == nil {
				t.writeMu.Lock()
				t.h.writeEvent(t.c, t.h.errorEvent(t.req, msg, AIErrorCodeProjectApprovalTask))
				t.writeMu.Unlock()
			}
			t.close()
			return nil
		}

		// 绑定已在 validateProjectTaskSearchOutput 中校验，这里输出可直接下发
		// 给前端的 projectSelectedTasks（activityId）。
		selectedTasks, _ := selectProjectTasks(result.Tasks, t.deps.entries)

		// 与签核任务筛选一致：基于会话数据与本轮正文生成本轮推荐问题。
		var suggestions []AISuggestionItem
		if recommendAgent, rerr := t.h.recommendAgentFor(ctx, t.req); rerr == nil {
			conversation := t.deps.message
			if strings.TrimSpace(result.Message) != "" {
				conversation += "\n\n" + result.Message
			}
			if s, serr := t.h.generateRecommendQuestions(ctx, recommendAgent, t.deps.page, nil, nil, t.deps.itemData, t.deps.additionalItems, conversation); serr == nil {
				suggestions = s
			}
		}

		// 终止事件结构化载荷落库：projectSelectedTasks 只含任务绑定，Content
		// 保持正文纯文本不变，载荷供官方历史接口回放任务选择卡片。绑定校验
		// 失败的轮次在上方的违约分支提前返回，不会留下不可用载荷。
		t.asstMsg.AIStructuredPayload = marshalAIChatEventPayload(&AIChatEventPayload{
			Intent:               string(IntentProjectApprovalSearch),
			EventType:            AIEventProjectApprovalTaskSelection,
			ProjectSelectedTasks: selectedTasks,
			Suggestions:          suggestions,
		})
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist ai chat payload for message %s: %v", t.asstMsg.ID, err)
		}

		// 单条 project_approval_task_selection 终止事件：正文说明复用 message，
		// 任务绑定在 projectSelectedTasks（只含 activityId），推荐问题在
		// suggestions；其后不追加 answer_done，也不回显模型输出 envelope。
		if t.c.Request.Context().Err() != nil {
			t.close()
			return nil
		}
		t.writeMu.Lock()
		t.h.writeEvent(t.c, AIEvent{
			Version:              t.req.Version,
			Type:                 AIEventProjectApprovalTaskSelection,
			ConversationID:       t.req.ConversationID,
			RequestID:            t.req.RequestID,
			Message:              result.Message,
			ProjectSelectedTasks: selectedTasks,
			Suggestions:          suggestions,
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
		t.writeMu.Lock()
		t.h.writeEvent(t.c, t.h.errorEvent(t.req, data.Error, AIErrorCodeProjectApprovalTask))
		t.writeMu.Unlock()
		t.close()
		return nil
	})
}

// handleProjectApprovalSearchMessage 处理项目任务筛选意图的消息：同步动态
// 字段、回填任务索引/itemData，以 AgentQA 驱动项目任务筛选智能体在索引中
// 筛选任务（思考/工具进度实时流式输出），完成时校验绑定并发出单条
// project_approval_task_selection 终止事件。该流程只在「任务筛选开关开启 +
// 页面为 projectApproval」时被触发（见 intent.go 的
// shouldProjectApprovalSearch）。
func (h *AIChatHandler) handleProjectApprovalSearchMessage(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	// 主智能体参数仅保持 intentHandler 接口形状；任务筛选轮始终使用专用
	// 项目任务筛选智能体（project_approval_search_agent_id → 主智能体）。

	searchAgent, err := h.resolveProjectApprovalSearchAgent(ctx)
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, err.Error(), AIErrorCodeProjectApprovalTask))
		return
	}

	session, err := h.getOrCreateSession(ctx, req.ConversationID, tenantID)
	if err != nil || session == nil {
		h.writeEvent(c, h.errorEvent(req, "failed to create session", AIErrorCodeProjectApprovalTask))
		return
	}

	// 动态字段同步（整体替换语义）：携带新值时合并落库，省略时沿用旧值。
	h.syncProjectApprovalContext(ctx, session, req)
	if len(req.ItemData) == 0 || len(req.ApprovalTaskIndex) == 0 || len(req.AdditionalItems) == 0 {
		if ac := h.loadProjectApprovalContext(ctx, session.ID); ac != nil {
			if len(req.ItemData) == 0 {
				req.ItemData = ac.ItemData
			}
			if len(req.ApprovalTaskIndex) == 0 {
				req.ApprovalTaskIndex = ac.ApprovalTaskIndex
			}
			if len(req.AdditionalItems) == 0 {
				req.AdditionalItems = ac.AdditionalItems
			}
		}
	}
	page := req.Page
	if page == nil {
		if p, _, _, _, _ := h.loadStartContext(ctx, session.ID); p != nil {
			page = p
			req.Page = p
		}
	}

	// 持久化用户消息，保证会话历史完整（任务筛选意图不携带附件）。
	if _, err := h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:           session.ID,
		Role:                "user",
		Content:             req.Message,
		RequestID:           req.RequestID,
		IsCompleted:         true,
		CreatedAt:           time.Now(),
		AIStructuredPayload: marshalAIChatRequestPayload(req),
	}); err != nil {
		h.writeEvent(c, h.errorEvent(req, "failed to persist user message: "+err.Error(), AIErrorCodeProjectApprovalTask))
		return
	}

	entries, err := parseProjectTaskIndex(req.ApprovalTaskIndex)
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, "invalid approvalTaskIndex payload: "+err.Error(), AIErrorCodeProjectApprovalTask))
		return
	}

	// 没有任务索引时无法筛选：返回正常的终止事件（空列表 + 说明），而不是
	// 让模型凭空编造任务。
	if len(entries) == 0 {
		const noIndexMessage = "当前没有可用的项目任务索引，无法筛选任务。请刷新页面或重新进入项目签审页面后再试。"
		h.persistProjectApprovalSearchReply(ctx, session, req, searchAgent, noIndexMessage, "")
		h.writeEvent(c, AIEvent{
			Version:        req.Version,
			Type:           AIEventProjectApprovalTaskSelection,
			ConversationID: req.ConversationID,
			RequestID:      req.RequestID,
			Message:        noIndexMessage,
		})
		return
	}

	// 任务筛选也像 search 意图一样走 AgentQA：思考/工具进度实时流式输出，
	// 完成后再解析最终答案、校验绑定并发出单条终止事件。
	searchAgent = h.applyProjectApprovalSearchModel(ctx, req, searchAgent)

	metadata := buildProjectTaskSearchMetadata(page, req.ApprovalTaskIndex, req.AdditionalItems)
	lang := detectReplyLanguage(req.Message)

	// 预创建助手消息：智能体步骤与最终正文落库，后续轮次可基于历史继续。
	assistantMsg, err := h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:     session.ID,
		Role:          "assistant",
		RequestID:     req.RequestID,
		IsCompleted:   false,
		CreatedAt:     time.Now(),
		AgentID:       searchAgent.ID,
		AgentTenantID: searchAgent.TenantID,
		ModelID:       searchAgent.Config.ModelID,
	})
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, "failed to persist assistant message: "+err.Error(), AIErrorCodeProjectApprovalTask))
		return
	}

	qaReq := &types.QARequest{
		Session:            session,
		Query:              req.Message,
		AssistantMessageID: assistantMsg.ID,
		CustomAgent:        searchAgent,
		WebSearchEnabled:   searchAgent.Config.WebSearchEnabled,
		Metadata:           metadata,
	}
	logger.Infof(ctx, "[ai-chat] project task selection via AgentQA: agent=%s model=%s indexTasks=%d",
		searchAgent.ID, searchAgent.Config.ModelID, len(entries))

	bus := event.NewEventBus()
	done := make(chan struct{})
	base := newAIStreamTranslator(h, c, req, assistantMsg, session.TenantID, done)
	translator := newProjectTaskSelectionTranslator(base, &projectTaskSelectionDeps{
		h:               h,
		agent:           searchAgent,
		message:         req.Message,
		metadata:        metadata,
		lang:            lang,
		page:            page,
		itemData:        req.ItemData,
		additionalItems: req.AdditionalItems,
		entries:         entries,
	})
	translator.subscribe(bus)

	go func() {
		defer translator.close()
		// 多数运行期失败由 AgentQA 发到事件总线；部分装配失败（如开启知识
		// 检索却未配置 rerank 模型）在引擎创建前直接返回，需在此补发终止
		// 错误帧。
		if err := h.sessionService.AgentQA(ctx, qaReq, bus); err != nil {
			t := translator
			if t.c.Request.Context().Err() == nil {
				t.writeMu.Lock()
				t.h.writeEvent(t.c, t.h.errorEvent(t.req, err.Error(), AIErrorCodeProjectApprovalTask))
				t.writeMu.Unlock()
			}
		}
	}()

	select {
	case <-done:
	case <-c.Request.Context().Done():
	}
}
