package aichat

// 本文件实现 normal 意图（普通问答）的处理：把用户消息送入真正的智能体引擎
// （AgentQA），并将每个智能体步骤（思考/工具调用/工具结果/引用/回答）以 AIEvent
// 流式输出。aiStreamTranslator 负责事件总线 -> SSE 协议的翻译与助手消息落库。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/agent/skills"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// handleAgentTurn 将用户消息送入真正的智能体引擎（AgentQA），
// 将每个智能体步骤（思考/工具调用/工具结果/引用/回答）以 AIEvent 流式输出。
// 助手消息预先创建，并在智能体完成后标记完成，从而持久化多轮历史和 AgentSteps。
// 对话模型遵循请求体 model_id > ai_chat.model_id > 智能体自身 model_id 的优先级。
func (h *AIChatHandler) handleAgentTurn(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	// 覆盖后的副本同时驱动 AgentQA 的模型解析与助手消息落库的 ModelID，
	// 两者必须是同一个值，否则日志/账单记的模型与实际调用的对不上。
	agent = h.applyModelOverride(ctx, req, agent)

	session, err := h.getOrCreateSession(ctx, req.ConversationID, tenantID)
	if err != nil || session == nil {
		h.writeEvent(c, h.errorEvent(req, "failed to create session"))
		return
	}

	// 若本轮请求未携带页面/筛选数据，则回填 start 阶段持久化的基础数据，
	// 保证后续 normal 对话仍能获得会话基础上下文（而非只依赖当轮请求）。
	page, searchFields, searchBody, itemData, additionalItems := h.loadStartContext(ctx, session.ID)
	if req.Page == nil {
		req.Page = page
	}
	if len(req.SearchFields) == 0 {
		req.SearchFields = searchFields
	}
	if len(req.SearchBody) == 0 {
		req.SearchBody = searchBody
	}
	if len(req.ItemData) == 0 {
		req.ItemData = itemData
	}
	if len(req.AdditionalItems) == 0 {
		req.AdditionalItems = additionalItems
	}
	// processApproval 会话：动态字段走独立同步通道（start 与历次 message 的
	// 合并结果），其 itemData 比 start 时刻的快照新，优先回填；携带新值时
	// 同步落库供后续轮次沿用。普通咨询据此拿到最新任务/草案数据。
	if req.Page != nil && req.Page.PageType == PageTypeProcessApproval {
		h.syncApprovalContext(ctx, session, req)
		if len(req.ItemData) == 0 || len(req.ApprovalTaskIndex) == 0 || len(req.AdditionalItems) == 0 {
			if ac := h.loadApprovalContext(ctx, session.ID); ac != nil {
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
	}

	if _, err := h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:   session.ID,
		Role:        "user",
		Content:     req.Message,
		RequestID:   req.RequestID,
		IsCompleted: true,
		CreatedAt:   time.Now(),
		// 附件随用户消息持久化：多轮历史构建器会把它重新拼进上下文。
		Images:              req.processedImages,
		Attachments:         req.processedAttachments,
		AIStructuredPayload: marshalAIChatRequestPayload(req),
	}); err != nil {
		h.writeEvent(c, h.errorEvent(req, "failed to persist user message: "+err.Error()))
		return
	}

	assistantMsg, err := h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:        session.ID,
		Role:             "assistant",
		RequestID:        req.RequestID,
		IsCompleted:      false,
		CreatedAt:        time.Now(),
		AgentID:          agent.ID,
		AgentTenantID:    agent.TenantID,
		ModelID:          agent.Config.ModelID,
		ExecutionContext: buildAIExecutionContext(ctx, agent),
	})
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, "failed to persist assistant message: "+err.Error()))
		return
	}

	// 仅附件无文本时，替用户补一句默认提问（用户消息仍落库原文），
	// 与官方接口的 upload-only 语义一致。
	query := req.Message
	if strings.TrimSpace(query) == "" && req.hasUploads {
		query = types.UploadOnlyQuestion(types.LanguageFromContextOrDefault(ctx))
	}

	qaReq := &types.QARequest{
		Session:            session,
		Query:              query,
		AssistantMessageID: assistantMsg.ID,
		CustomAgent:        agent,
		// AgentQA combines this per-request switch with the agent-level setting.
		// AI chat has no separate request toggle, so preserve the configured
		// agent capability for normal-intent turns instead of letting the bool
		// zero value disable web search.
		WebSearchEnabled: agent.Config.WebSearchEnabled,
		// 附件注入：文档内容由 AgentQA 拼进 query；图片按模型视觉能力直传
		// 或以 VLM 描述降级（见 attachments.go 的处理）。
		Attachments:      req.processedAttachments,
		ImageURLs:        req.imageURLs,
		ImageDescription: req.imageDescription,
		Metadata:         buildAIMetadata(req),
	}

	bus := event.NewEventBus()
	done := make(chan struct{})
	translator := newAIStreamTranslator(h, c, req, assistantMsg, session.TenantID, done)
	translator.subscribe(bus)

	go func() {
		defer translator.close()
		// Most runtime failures are emitted by AgentQA onto the event bus. Some
		// setup failures (for example an enabled knowledge_search tool without a
		// rerank model) occur before the engine exists and are returned directly.
		// Do not discard those errors: the HTTP status is already 200 for this
		// SSE response, so the client can only learn about the failure from a
		// terminal stream error frame.
		if err := h.sessionService.AgentQA(ctx, qaReq, bus); err != nil {
			translator.write(AIEventError, err.Error(), true, map[string]interface{}{
				"stage": "agent_execution",
			})
		}
	}()

	select {
	case <-done:
	case <-c.Request.Context().Done():
	}
}

// aiStreamTranslator 订阅智能体 EventBus，将每个事件转换为 AIEvent SSE 协议，
// 同时累积助手消息状态（最终回答、引用、智能体步骤），以便完成时持久化。
type aiStreamTranslator struct {
	h        *AIChatHandler
	c        *gin.Context
	req      *AIChatRequest
	asstMsg  *types.Message
	tenantID uint64
	done     chan struct{}

	mu        sync.Mutex
	closeOnce sync.Once
	answered  bool
	final     strings.Builder
	refs      []*types.SearchResult
	// writeMu 串行化对 SSE 响应的写入。EventBus 的 handler 运行在发射方协程上，
	// 引擎并行执行工具时（ParallelToolCalls）多个 tool 事件会并发到达；gin 的
	// ResponseWriter 非并发安全，交错写入会破坏 chunked 编码导致客户端断连。
	writeMu sync.Mutex
}

func newAIStreamTranslator(
	h *AIChatHandler,
	c *gin.Context,
	req *AIChatRequest,
	asstMsg *types.Message,
	tenantID uint64,
	done chan struct{},
) *aiStreamTranslator {
	return &aiStreamTranslator{
		h:        h,
		c:        c,
		req:      req,
		asstMsg:  asstMsg,
		tenantID: tenantID,
		done:     done,
	}
}

func (t *aiStreamTranslator) close() {
	t.closeOnce.Do(func() { close(t.done) })
}

// collectAndRewriteArtifacts 复刻官方 /agent-chat 完成路径中的产物处理：排空
// 会话沙箱输出目录、解析答案引用的文件名、把 sandbox: 引用重写为稳定句柄、把
// 产物列表附到助手消息（不推送事件）。返回本轮产物列表、（可能重写过的）最终
// 回答文本，以及是否有产物。事件推送由调用方决定（normal 流发 artifacts 事件，
// skill 流还要先内联 previews 再发 answer_done）。
//
// 全程 best-effort：collector 未接入、会话未绑定沙箱或本轮没有产物时，
// 原文返回且 hasAttached=false，不打断完成路径。
func (t *aiStreamTranslator) collectAndRewriteArtifacts(
	ctx context.Context,
	final string,
) (types.MessageArtifacts, string, bool) {
	collector := t.h.artifactCollector
	if collector == nil || t.asstMsg.SessionID == "" {
		return nil, final, false
	}
	// 客户端可能在回答结束后立即断开；回收需脱离请求生命周期继续执行，
	// 与 Web 端的 WithoutCancel 一致。租户显式注入，避免事件总线上下文
	// 缺失时收集器读不到沙箱绑定。
	collectCtx := context.WithValue(context.WithoutCancel(ctx), types.TenantIDContextKey, t.tenantID)
	artifacts, err := collector.CollectWithNotify(
		collectCtx,
		t.asstMsg.SessionID,
		t.asstMsg.ID,
		t.tenantID,
		skills.ArtifactOutputDir(),
		nil,
	)
	if err != nil {
		logger.Warnf(ctx, "artifact collect failed session=%s message=%s: %v",
			t.asstMsg.SessionID, t.asstMsg.ID, err)
	}

	// 答案可能引用本轮未重新生成的文件（如多轮对话复用早前产物），因此
	// 除本轮收集结果外，还需合并会话内已知产物来解析引用——与 Web 端的
	// 候选顺序一致：本轮优先，同名文件由最新版本兜底。
	known := collector.SessionArtifacts(collectCtx, t.asstMsg.SessionID)
	referenced := referencedArtifacts(
		final,
		mergeArtifactLists(artifacts, artifactsNewestFirst(known)),
	)
	previous := historyOnlyArtifacts(referenced, artifacts)

	if attached := mergeArtifactLists(artifacts, referenced); len(attached) > 0 {
		t.asstMsg.Artifacts = attached
		final = rewriteArtifactReferences(final, attached)
		// 复用的历史产物同样归属本条消息：删除原消息不会让这里的引用失效。
		collector.BindArtifactsToMessage(collectCtx, t.asstMsg.ID, previous)
		final = types.ClarifyArtifactVersions(final, attached, previous,
			types.LanguageFromContextOrDefault(ctx))
		return attached, final, true
	}
	return nil, final, false
}

// finalizeArtifacts 是 normal 流的产物处理入口：收集产物、重写引用，并在有
// 产物时推送 artifacts 事件。
func (t *aiStreamTranslator) finalizeArtifacts(ctx context.Context, final string) string {
	attached, final, hasAttached := t.collectAndRewriteArtifacts(ctx, final)
	if hasAttached {
		t.writeArtifacts(attached, final)
	}
	return final
}

// writeArtifacts 发出 artifacts 事件：每个产物携带公开元数据与下载路径，
// final_content 为引用重写后的完整答案，客户端可用其替换已流式输出的
// sandbox: 占位文本。下载路径走官方会话产物端点，鉴权与本接口一致。
func (t *aiStreamTranslator) writeArtifacts(artifacts types.MessageArtifacts, finalContent string) {
	if t.c.Request.Context().Err() != nil {
		return
	}
	views := publicArtifactViews(artifacts)
	for _, view := range views {
		index, _ := view["index"].(int)
		view["download_path"] = fmt.Sprintf(
			"/api/v1/sessions/%s/messages/%s/artifacts/%d/download",
			t.asstMsg.SessionID, t.asstMsg.ID, index)
	}
	t.write(AIEventArtifacts, "", false, map[string]interface{}{
		"session_id":           t.asstMsg.SessionID,
		"assistant_message_id": t.asstMsg.ID,
		"artifacts":            views,
		"final_content":        finalContent,
	})
}

func (t *aiStreamTranslator) write(typ, content string, done bool, data map[string]interface{}) {
	// 若客户端已断开，则不再写入已结束的响应写入器（避免后台协程写入）。
	if t.c.Request.Context().Err() != nil {
		return
	}
	ev := AIEvent{
		Version:        t.req.Version,
		Type:           typ,
		ConversationID: t.req.ConversationID,
		RequestID:      t.req.RequestID,
		Content:        content,
		Done:           done,
		Data:           data,
	}
	if typ == AIEventError {
		// SSE has already started, so an upstream HTTP 429 cannot change this
		// request's HTTP status. Emit the standard stream error shape as well as
		// the AI-chat fields, allowing clients to surface quota/reset messages.
		ev.ID = t.req.RequestID
		ev.ResponseType = AIEventError
		if ev.Data == nil {
			ev.Data = make(map[string]interface{})
		}
		ev.Data["error"] = content
	}
	t.writeMu.Lock()
	t.h.writeEvent(t.c, ev)
	t.writeMu.Unlock()
}

// writeAdminInfo 把 record_admin_info 的调用翻译成专属的 admin_info 事件：
// content 为记录的事实文本，data 携带 category 与 tool_call_id。该工具不再走
// 通用 tool_call/tool_result 帧，管理员层在协议上有独立的事件类型，前端无需
// 再按 tool_name 匹配工具调用卡片。
func (t *aiStreamTranslator) writeAdminInfo(data event.AgentToolCallData) {
	category := "notes"
	if v, ok := data.Arguments["category"].(string); ok {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			category = trimmed
		}
	}
	detail := ""
	if v, ok := data.Arguments["detail"].(string); ok {
		detail = v
	}
	t.write(AIEventAdminInfo, detail, false, map[string]interface{}{
		"category":     category,
		"tool_call_id": data.ToolCallID,
	})
}

// writeAnswerDone 发出终止的 answer_done 事件，携带会话和助手消息 ID，
// 便于客户端拉取后续推荐问题。
func (t *aiStreamTranslator) writeAnswerDone() {
	t.write(AIEventAnswerDone, "", true, map[string]interface{}{
		"session_id":           t.asstMsg.SessionID,
		"assistant_message_id": t.asstMsg.ID,
	})
}

// writeSuggestions 发出终止的 suggestions 事件，作为 normal 对话流末尾的推荐问题。
func (t *aiStreamTranslator) writeSuggestions(suggestions []AISuggestionItem) {
	if t.c.Request.Context().Err() != nil {
		return
	}
	t.writeMu.Lock()
	t.h.writeEvent(t.c, AIEvent{
		Version:        t.req.Version,
		Type:           AIEventSuggestions,
		ConversationID: t.req.ConversationID,
		RequestID:      t.req.RequestID,
		Suggestions:    suggestions,
	})
	t.writeMu.Unlock()
}

// subscribeProgress 订阅智能体回合的进度事件（思考/工具调用/工具结果/引用/反思）
// 并映射为 SSE 事件，同时在本地累积知识引用。完成类事件（final answer /
// complete / error）与流程语义相关，由各流程自行订阅：normal 流见 subscribe，
// 搜索草稿流见 searchDraftTranslator.subscribe。
func (t *aiStreamTranslator) subscribeProgress(bus *event.EventBus) {
	bus.On(event.EventAgentThought, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentThoughtData)
		if !ok {
			return nil
		}
		t.write(AIEventThinking, data.Content, data.Done, map[string]interface{}{"iteration": data.Iteration})
		return nil
	})

	bus.On(event.EventAgentToolCall, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentToolCallData)
		if !ok {
			return nil
		}
		if data.ToolName == agenttools.ToolRecordAdminInfo {
			t.writeAdminInfo(data)
			return nil
		}
		t.write(AIEventToolCall, fmt.Sprintf("Calling tool: %s", data.ToolName), false, map[string]interface{}{
			"tool_name":    data.ToolName,
			"arguments":    data.Arguments,
			"tool_call_id": data.ToolCallID,
		})
		return nil
	})

	bus.On(event.EventAgentToolResult, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentToolResultData)
		if !ok {
			return nil
		}
		if data.ToolName == agenttools.ToolRecordAdminInfo {
			// 记录内容已在 tool_call 时通过 admin_info 事件完整下发（参数即全部
			// 载荷），执行结果对客户端没有增量信息，不再发通用 tool_result 帧。
			return nil
		}
		content := agenttools.StreamContentForToolResult(data.ToolName, data.Success, data.Error, data.Data)
		t.write(AIEventToolResult, content, false, map[string]interface{}{
			"tool_name":   data.ToolName,
			"success":     data.Success,
			"duration_ms": data.Duration,
		})
		return nil
	})

	bus.On(event.EventAgentReferences, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentReferencesData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		if refs, ok := data.References.([]*types.SearchResult); ok {
			t.refs = append(t.refs, refs...)
		}
		t.mu.Unlock()
		t.write(AIEventReferences, "", false, map[string]interface{}{"references": data.References})
		return nil
	})

	bus.On(event.EventAgentReflection, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentReflectionData)
		if !ok {
			return nil
		}
		t.write(AIEventReflection, data.Content, data.Done, nil)
		return nil
	})
}

// subscribe 将智能体事件总线上的每个事件映射为对应的 SSE 事件。
func (t *aiStreamTranslator) subscribe(bus *event.EventBus) {
	t.subscribeProgress(bus)

	bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentFinalAnswerData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		if data.Content != "" {
			t.answered = true
			t.final.WriteString(data.Content)
		}
		t.mu.Unlock()
		if data.Content != "" {
			t.write(AIEventAnswerChunk, data.Content, false, nil)
		}
		if data.Done {
			t.writeAnswerDone()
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
		answered := t.answered
		refs := append([]*types.SearchResult(nil), t.refs...)
		t.mu.Unlock()

		if !answered && data.FinalAnswer != "" {
			t.write(AIEventAnswerChunk, data.FinalAnswer, false, nil)
			t.writeAnswerDone()
			final = data.FinalAnswer
		}

		// 智能体模式下，知识引用通过 AgentCompleteData.KnowledgeRefs 提供
		// （而非独立的 EventAgentReferences）。将其与已累积的引用合并。
		var knowledgeRefs []*types.SearchResult
		for _, ref := range data.KnowledgeRefs {
			if sr, ok := ref.(*types.SearchResult); ok {
				knowledgeRefs = append(knowledgeRefs, sr)
			}
		}
		if len(knowledgeRefs) == 0 {
			knowledgeRefs = refs
		}
		if len(knowledgeRefs) > 0 {
			t.write(AIEventReferences, "", false, map[string]interface{}{"references": types.References(knowledgeRefs)})
		}

		// 回收本轮沙箱产物（图表/文件）：与官方 /agent-chat 完成路径同源——
		// 落盘新文件、把答案中的 sandbox: 引用重写为稳定句柄、把 artifacts
		// 附到助手消息，并推送 artifacts 事件。必须在 UpdateMessage 之前执行，
		// 落库的即重写后的最终文本，保证 Web UI 回看该会话时也能渲染产物。
		final = t.finalizeArtifacts(ctx, final)

		updateCtx := context.WithValue(context.WithoutCancel(ctx), types.TenantIDContextKey, t.tenantID)
		t.asstMsg.Content = final
		t.asstMsg.KnowledgeReferences = types.References(knowledgeRefs)
		if steps, ok := data.AgentSteps.([]types.AgentStep); ok {
			t.asstMsg.AgentSteps = agenttools.SanitizeAgentStepsForStorage(steps)
		}
		t.asstMsg.IsCompleted = true
		t.asstMsg.UpdatedAt = time.Now()
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist assistant message %s: %v", t.asstMsg.ID, err)
		}

		// 回答完成后触发后续问题生成（回答后推荐问题）。
		// 使用 WithoutCancel 以便在客户端断开后仍能继续执行。
		if t.h.suggestionService != nil {
			bgCtx := context.WithoutCancel(ctx)
			go func() {
				if _, err := t.h.suggestionService.EnsureFollowUps(bgCtx, t.asstMsg.SessionID, t.asstMsg.ID, false); err != nil {
					logger.Warnf(bgCtx, "follow-up suggestion generation failed for message %s: %v", t.asstMsg.ID, err)
				}
			}()
		}

		// 在 normal 对话流末尾追加推荐问题：基于会话基础数据与当前对话生成候选问题。
		// 使用回填后的 req（含 start 基础数据），以便推荐智能体获得完整上下文。
		if recommendAgent, rerr := t.h.recommendAgentFor(ctx, t.req); rerr == nil {
			conversation := t.req.Message
			if final != "" {
				conversation += "\n\n" + final
			}
			if suggestions, serr := t.h.generateRecommendQuestions(ctx, recommendAgent, t.req.Page, t.req.SearchFields, t.req.SearchBody, t.req.ItemData, t.req.AdditionalItems, conversation); serr == nil && len(suggestions) > 0 {
				t.writeSuggestions(suggestions)
			}
		}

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

// buildAIMetadata 将结构化的页面/搜索上下文组装为 types.JSON，
// 以便智能体通过 QARequest.Metadata 接收（直接注入智能体上下文，不会持久化到用户消息）。
func buildAIMetadata(req *AIChatRequest) types.JSON {
	ctxObj := map[string]interface{}{}
	if req.Page != nil {
		ctxObj["page"] = req.Page
	}
	if len(req.SearchFields) > 0 {
		ctxObj["searchFields"] = req.SearchFields
	}
	if len(req.SearchBody) > 0 {
		ctxObj["searchBody"] = req.SearchBody
	}
	if len(req.ItemData) > 0 {
		ctxObj["itemdata"] = req.ItemData
	}
	// 额外资讯：与 itemdata 同级的补充数据（数组或 JSON），由 AI 自行分析，
	// 不携带时不注入，保持与历史请求一致的行为。
	if len(req.AdditionalItems) > 0 {
		ctxObj["additionalItems"] = req.AdditionalItems
	}
	// processApproval 页：任务索引帮助普通咨询理解用户提及的单号/节点/分组。
	if len(req.ApprovalTaskIndex) > 0 {
		ctxObj["approvalTaskIndex"] = req.ApprovalTaskIndex
	}
	b, _ := json.Marshal(ctxObj)
	return types.JSON(b)
}

// buildAIExecutionContext 将智能体的后续推荐配置和语言环境快照到助手消息上，
// 以便推荐服务生成基于回答的推荐问题（“回答后推荐问题”选项）。
func buildAIExecutionContext(ctx context.Context, agent *types.CustomAgent) types.MessageExecutionContext {
	locale, _ := types.LanguageFromContext(ctx)
	if locale == "" {
		locale = types.DefaultLanguage()
	}
	ec := types.MessageExecutionContext{Locale: locale}
	if agent != nil && agent.Config.QuestionSuggestions != nil {
		if encoded, err := json.Marshal(agent.Config.QuestionSuggestions); err == nil {
			var suggestions types.QuestionSuggestionConfig
			if json.Unmarshal(encoded, &suggestions) == nil {
				ec.QuestionSuggestions = &suggestions
			}
		}
	}
	return ec
}
