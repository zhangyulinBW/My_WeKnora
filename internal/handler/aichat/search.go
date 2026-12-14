package aichat

// 本文件实现搜索意图的两阶段流程：识别搜索任务 -> 若缺少搜索字段则向前端索取，
// 否则生成搜索条件草稿、硬校验后发出 search_draft 或 need_clarification 事件。
// 该流程只在「搜索开关开启 + 页面为 largeTable」时被触发（见 intent.go 的 shouldSearch）。
// 条件生成与 normal 问答一致走 AgentQA（见 search_agent.go），search agent 关联的
// 知识库可通过 knowledge_search 工具参与字段判断。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// pendingAction 记录已识别但尚未解决的搜索任务状态，以 actionId 为键。
// v1 版本仅在内存中维护，重启后未完成的任务将丢失。
type pendingAction struct {
	ConversationID string
	RequestID      string
	Message        string
	Page           *AIPageContext
	// 第一阶段 message 已落存储的附件与图片：search_context 请求不是
	// message 类型、不经过上传处理，带附件的搜索任务靠这里回填，条件
	// 生成才看得到分析来源。
	Images           types.MessageImages
	Attachments      types.MessageAttachments
	ImageURLs        []string
	ImageDescription string
}

// handleSearchMessage 处理搜索意图的消息。
// 若会话在 start 阶段已携带 searchFields，则直接生成条件，避免前端往返；
// 否则要求前端提供 searchFields 和 conditionRules。
func (h *AIChatHandler) handleSearchMessage(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	session, err := h.getOrCreateSession(ctx, req.ConversationID, tenantID)
	if err != nil || session == nil {
		h.writeEvent(c, h.errorEvent(req, "failed to create session"))
		return
	}

	// 持久化用户消息，保证会话历史完整：largeTable 上带附件/图片的请求经
	// 意图模型判为 search 时进入这里（附件是条件生成的分析来源），附件
	// 同样随消息落库。
	_, _ = h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:           session.ID,
		Role:                "user",
		Content:             req.Message,
		RequestID:           req.RequestID,
		IsCompleted:         true,
		CreatedAt:           time.Now(),
		Images:              req.processedImages,
		Attachments:         req.processedAttachments,
		AIStructuredPayload: marshalAIChatRequestPayload(req),
	})

	// 若 start 阶段已提供 searchFields，则直接生成条件（conditionRules 包含在智能体上下文中）。
	// itemdata 与 normal 流同样回填：它不限于 singleData（largeTable 也可携带表格数据），
	// 条件生成可参考真实数据判断字段语义；additionalItems（额外资讯）同理回填。
	page, searchFields, searchBody, itemData, additionalItems := h.loadStartContext(ctx, session.ID)
	if len(req.ItemData) == 0 {
		req.ItemData = itemData
	}
	if len(req.AdditionalItems) == 0 {
		req.AdditionalItems = additionalItems
	}
	if len(searchFields) > 0 {
		h.generateAndEmitSearchDraft(ctx, c, req, session, page, searchFields, searchBody, req.ItemData, req.AdditionalItems, nil)
		return
	}

	// 缺少搜索字段：生成 actionID 存下待处理状态，通知前端补齐 searchFields/conditionRules。
	actionID := uuid.New().String()
	h.mu.Lock()
	h.actions[actionID] = &pendingAction{
		ConversationID:   req.ConversationID,
		RequestID:        req.RequestID,
		Message:          req.Message,
		Page:             req.Page,
		Images:           req.processedImages,
		Attachments:      req.processedAttachments,
		ImageURLs:        req.imageURLs,
		ImageDescription: req.imageDescription,
	}
	h.mu.Unlock()

	h.writeEvent(c, AIEvent{
		Version:        req.Version,
		Type:           AIEventNeedSearchContext,
		ConversationID: req.ConversationID,
		RequestID:      req.RequestID,
		ActionID:       actionID,
		Required:       []string{"searchFields", "conditionRules"},
	})
}

// handleSearchContext 是搜索流程的第二阶段（当 start 未提供 searchFields 时）：
// 生成条件 + searchBody，校验后返回 search_draft 或 need_clarification。
func (h *AIChatHandler) handleSearchContext(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	h.mu.Lock()
	action := h.actions[req.ActionID]
	h.mu.Unlock()
	if action == nil {
		h.writeEvent(c, h.errorEvent(req, "action not found: "+req.ActionID))
		return
	}

	// 第二阶段请求由前端补齐字段触发，可不回传原始用户消息与页面上下文；
	// 回填第一阶段记录的值，保证条件生成仍面向用户的原始请求。
	if strings.TrimSpace(req.Message) == "" {
		req.Message = action.Message
	}
	if req.Page == nil {
		req.Page = action.Page
	}
	// 第二阶段请求不经过上传处理：回填第一阶段已落存储的附件与图片，带
	// 附件的搜索任务在这里才不会丢失分析来源。
	req.processedImages = action.Images
	req.processedAttachments = action.Attachments
	req.imageURLs = action.ImageURLs
	req.imageDescription = action.ImageDescription
	session, err := h.getOrCreateSession(ctx, action.ConversationID, tenantID)
	if err != nil || session == nil {
		h.writeEvent(c, h.errorEvent(req, "failed to create session"))
		return
	}
	// 第二阶段请求同样不重复携带页面数据，itemdata 与 additionalItems 从
	// start 上下文回填。
	if _, _, _, itemData, additionalItems := h.loadStartContext(ctx, session.ID); len(req.ItemData) == 0 || len(req.AdditionalItems) == 0 {
		if len(req.ItemData) == 0 {
			req.ItemData = itemData
		}
		if len(req.AdditionalItems) == 0 {
			req.AdditionalItems = additionalItems
		}
	}

	h.generateAndEmitSearchDraft(ctx, c, req, session, action.Page, req.SearchFields, req.SearchBody, req.ItemData, req.AdditionalItems, req.ConditionRules)
}

// generateAndEmitSearchDraft 根据给定的 searchFields（及可选的 conditionRules），
// 以 AgentQA 方式驱动 search agent 生成搜索条件（进度事件流式输出），校验后
// 发出 search_draft 或 need_clarification 事件。与 normal 流（handleAgentTurn）
// 共用同一引擎路径：search agent 关联的知识库通过 knowledge_search 工具参与
// 字段判断，系统提示词占位符（{{current_time}} 等）由引擎侧统一渲染。
func (h *AIChatHandler) generateAndEmitSearchDraft(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	session *types.Session,
	page *AIPageContext,
	searchFields []AISearchField,
	searchBody json.RawMessage,
	itemData json.RawMessage,
	additionalItems json.RawMessage,
	rules *AIConditionRules,
) {
	// 搜索条件生成使用专门的 search agent（其 system_prompt 定义搜索规则），
	// 若未配置 ai_chat.search_agent_id 则回退到主智能体。
	searchAgent, err := h.resolveSearchAgent(ctx)
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, err.Error()))
		return
	}
	// 与 normal 流不同，这里优先使用 search agent 自己配置的模型：
	// search agent 是专门为条件生成调校的（模型/温度/预算），ai_chat.model_id
	// 的全局覆盖只在该智能体未声明模型时兜底（经 QARequest.SummaryModelID）。
	qaModelID := ""
	if strings.TrimSpace(searchAgent.Config.ModelID) == "" &&
		h.config != nil && h.config.AIChat != nil {
		qaModelID = h.config.AIChat.ModelID
	}

	// 预创建助手消息：智能体步骤与最终草稿 JSON 落库，后续轮次的 refinement
	// （如「改成去年」）能基于历史条件继续。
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
		h.writeEvent(c, h.errorEvent(req, "failed to persist assistant message: "+err.Error()))
		return
	}

	// Query 保持用户原始消息（供语言检测与检索工具构造查询）；结构化上下文
	// 与任务指令经 Metadata 注入，由 AgentQA 追加到智能体查询之后。
	qaReq := &types.QARequest{
		Session:            session,
		Query:              req.Message,
		AssistantMessageID: assistantMsg.ID,
		CustomAgent:        searchAgent,
		SummaryModelID:     qaModelID,
		WebSearchEnabled:   searchAgent.Config.WebSearchEnabled,
		// 附件注入与 normal 流一致：文档内容由 AgentQA 拼进 query，图片按
		// search agent 模型的视觉能力直传或以描述降级（见 attachments.go）。
		Attachments:      req.processedAttachments,
		ImageURLs:        req.imageURLs,
		ImageDescription: req.imageDescription,
		Metadata:         buildSearchMetadata(page, searchFields, searchBody, itemData, additionalItems, rules),
	}
	logger.Infof(ctx, "[ai-chat] search draft via AgentQA: agent=%s model=%s searchFields=%d images=%d attachments=%d",
		searchAgent.ID, searchAgent.Config.ModelID, len(searchFields), len(req.imageURLs), len(req.processedAttachments))

	bus := event.NewEventBus()
	done := make(chan struct{})
	base := newAIStreamTranslator(h, c, req, assistantMsg, session.TenantID, done)
	translator := newSearchDraftTranslator(base, &searchDraftDeps{
		h:               h,
		agent:           searchAgent,
		message:         req.Message,
		page:            page,
		searchFields:    searchFields,
		searchBody:      searchBody,
		itemData:        itemData,
		additionalItems: additionalItems,
		rules:           rules,
		lang:            detectReplyLanguage(req.Message),
	})
	translator.subscribe(bus)

	go func() {
		defer translator.close()
		// 多数运行期失败由 AgentQA 发到事件总线；部分装配失败（如开启
		// knowledge_search 却未配置 rerank 模型）在引擎创建前直接返回，
		// 需在此补发终止错误帧。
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

// loadStartContext 返回会话中最近一条 "start" 消息存储的
// page/searchFields/searchBody/itemData/additionalItems，
// 以便搜索流程复用，无需再次与前端交互。
func (h *AIChatHandler) loadStartContext(
	ctx context.Context,
	sessionID string,
) (*AIPageContext, []AISearchField, json.RawMessage, json.RawMessage, json.RawMessage) {
	msgs, err := h.messageService.GetRecentMessagesBySession(ctx, sessionID, 50)
	if err != nil {
		return nil, nil, nil, nil, nil
	}
	// 消息按时间升序；从后往前扫描最新的 "start" 消息。
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m == nil || m.Role != "start" {
			continue
		}
		var payload struct {
			Page            *AIPageContext  `json:"page"`
			SearchBody      json.RawMessage `json:"searchBody"`
			SearchFields    []AISearchField `json:"searchFields"`
			ItemData        json.RawMessage `json:"itemdata"`
			AdditionalItems json.RawMessage `json:"additionalItems"`
		}
		if err := json.Unmarshal([]byte(m.Content), &payload); err != nil {
			continue
		}
		// 历史 start 消息可能只带 data_type（旧前端），回读时同样归一化进 Type。
		normalizeSearchFields(payload.SearchFields)
		return payload.Page, payload.SearchFields, payload.SearchBody, payload.ItemData, payload.AdditionalItems
	}
	return nil, nil, nil, nil, nil
}

// buildSearchPrompt 组装纠正重试（searchDraftDeps.repair）所需的用户侧上下文。
// 任务契约（输出格式、字段与操作符规则等）完全由 search agent 的系统提示词
// 定义，这里只提供结构化上下文与用户请求原文，不重复任何契约条款。
func buildSearchPrompt(
	message string,
	page *AIPageContext,
	searchFields []AISearchField,
	itemData json.RawMessage,
	additionalItems json.RawMessage,
	rules *AIConditionRules,
	lang string,
) string {
	ctxObj := map[string]interface{}{}
	if page != nil {
		ctxObj["page"] = page
	}
	if searchFields != nil {
		ctxObj["searchFields"] = searchFields
	}
	if len(itemData) > 0 {
		ctxObj["itemdata"] = itemData
	}
	if len(additionalItems) > 0 {
		ctxObj["additionalItems"] = additionalItems
	}
	// 与 buildSearchMetadata 一致：无 conditionRules 时用当前日期合成 dateContext，
	// 保证纠正重试的输出与主路径的日期基准相同。
	if rules != nil && rules.DateContext.CurrentDate != "" {
		ctxObj["dateContext"] = rules.DateContext
	} else {
		ctxObj["dateContext"] = AIDateContext{
			CurrentDate: time.Now().Format("2006-01-02"),
			Timezone:    time.Local.String(),
			ValueFormat: "YYYY-MM-DD",
		}
	}
	ctxJSON, _ := json.Marshal(ctxObj)

	var sb strings.Builder
	sb.WriteString("[用户提供的结构化上下文]\n")
	sb.WriteString(string(ctxJSON))
	sb.WriteString("\n\n")
	sb.WriteString("用户请求：" + message)
	sb.WriteString("\n\n[回复语言：" + lang + "]")
	return sb.String()
}

// searchTurnKind 是一轮搜索任务最终的完结方式，由 classifySearchTurn 根据
// 模型输出判定。
type searchTurnKind int

const (
	// searchTurnExecutable：本轮是可直接执行的搜索草稿，以 search_draft 事件
	// 结束。「清空 / 刷新筛选」这类 filters 为空的结果也属于可执行草稿。
	searchTurnExecutable searchTurnKind = iota
	// searchTurnNeedConfirm：模型判定需要用户确认或补充信息后才能生成条件
	// （找不到对应字段、需求不明确、操作符不支持等）。本轮没有可执行条件，
	// 以正文完结（answer_chunk + answer_done），不发出 search_draft。
	searchTurnNeedConfirm
	// searchTurnUndeclared：模型既没有写 needUserConfirm，也没有给出任何
	// 条件，无法判断是「追问」还是「清空筛选」，需要回炉让模型表态。
	searchTurnUndeclared
)

// classifySearchTurn 判定一轮搜索任务该如何结束。
//
// 为什么需要这个判定：search agent 在需求不充分时会输出一段追问（例如
// 「"共用图"在当前可查询字段中找不到对应字段，请确认」），但输出仍是
// search_draft 的形态——conditions 缺失、searchBody.filters 为空数组。前端
// 只认事件类型：收到 search_draft 就把它当可执行草稿去校验字段与
// ItemType，空草稿校验不过，用户看到的是「Invalid search draft or
// mismatched ItemType」，而不是模型那句追问。
//
// 因此「是不是可执行草稿」不能靠事件形态判断，而要由模型明确表态：
//   - needUserConfirm=true 或 error 非空 → 需要用户确认，走正文；
//   - 否则只要给出了条件（conditions 或 filters 任一非空）→ 可执行；
//   - 两者都不成立 → 未表态（searchTurnUndeclared），调用方回炉一次。
//
// 这里刻意不在后端解析用户原话（例如出现「清空」就当作清空筛选）：
// 用户的措辞和真实意图之间的关系是模型该做的业务判断，后端用关键词
// 去猜，迟早会把「把名称全部清空的零件找出来」这类句子判错。
func classifySearchTurn(result *AISearchResult) searchTurnKind {
	if result == nil {
		return searchTurnUndeclared
	}
	if (result.NeedUserConfirm != nil && *result.NeedUserConfirm) || strings.TrimSpace(result.Error) != "" {
		return searchTurnNeedConfirm
	}
	// 模型显式写了 needUserConfirm=false：它已确认本轮可执行，空 filters
	// 就是用户要的结果（清空 / 刷新 / 查看全部），不必再看有没有条件。
	if result.NeedUserConfirm != nil {
		return searchTurnExecutable
	}
	if len(result.Conditions) > 0 || searchBodyHasFilters(result.SearchBody) {
		return searchTurnExecutable
	}
	return searchTurnUndeclared
}

// searchBodyHasFilters 报告草稿是否带有筛选条件。searchBody 缺失、不是
// 合法 JSON 或没有 filters 字段时都视为「没有条件」：这些形态同样区分不了
// 追问与清空筛选，应交由 classifySearchTurn 判为未表态。
func searchBodyHasFilters(searchBody json.RawMessage) bool {
	if len(searchBody) == 0 {
		return false
	}
	var body struct {
		Filters []json.RawMessage `json:"filters"`
	}
	if err := json.Unmarshal(searchBody, &body); err != nil {
		return false
	}
	return len(body.Filters) > 0
}

// parseSearchResult 提取并解析模型输出的 JSON。
func parseSearchResult(content string) (*AISearchResult, error) {
	jsonStr := extractJSONObject(content)
	var result AISearchResult
	if err := json.Unmarshal([]byte(jsonStr), &result); err != nil {
		preview := content
		if len(preview) > 300 {
			preview = preview[:300] + "..."
		}
		return nil, fmt.Errorf("%w (raw model output: %s)", err, preview)
	}
	return &result, nil
}

// extractJSONObject 去除 markdown 代码块标记，返回最外层的 JSON 对象。
func extractJSONObject(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start != -1 && end > start {
		return s[start : end+1]
	}
	return s
}

// detectReplyLanguage 根据查询内容判断回复语言：繁体中文、简体中文或英文。
func detectReplyLanguage(query string) string {
	const traditionalOnly = "這個頁麼數據嗎們說為對時單價報條資訊現請幫辦體裡點會還來國學間開關問見讓給從後過種樣長門頭實應務區號語詢發"
	if strings.ContainsAny(query, traditionalOnly) {
		return "繁体中文"
	}
	hasCJK, hasLatin := false, false
	for _, r := range query {
		switch {
		case r >= 0x4E00 && r <= 0x9FFF:
			hasCJK = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasLatin = true
		}
	}
	if !hasCJK && hasLatin {
		return "English"
	}
	return "简体中文"
}
