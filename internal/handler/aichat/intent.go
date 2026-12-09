package aichat

// 本文件实现 ai_chat 的意图分析与分发：把用户消息分类为类型化 Intent，
// 再经意图注册表分发到对应处理逻辑（search 结构化搜索 / approval 签审草案 /
// approval_search 签核任务筛选 / normal 智能体问答）。搜索与签核意图是否走
// 结构化流程分别由 shouldSearch、shouldApprove、shouldApprovalSearch 控制
// （config 开关 + 页面类型）。

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// Intent 是 ai_chat 协议内的类型化意图标识。
// 其字符串值与历史已落库的 intent 消息保持一致（"search"/"normal"），
// 保证新增意图不会破坏已有会话里已持久化的意图记录。
type Intent string

// 已识别的意图。normal 是默认/回退意图，search 是搜索任务意图，
// approval 是流程签审草案意图（仅 processApproval 页面生效），
// approval_search 是签核任务筛选意图（仅 processApproval 页面生效），
// project_approval 是项目任务汇报意图（仅 projectApproval 页面生效），
// project_approval_search 是项目任务筛选意图（仅 projectApproval 页面生效）。
const (
	IntentNormal                Intent = "normal"
	IntentSearch                Intent = "search"
	IntentApproval              Intent = "approval"
	IntentApprovalSearch        Intent = "approval_search"
	IntentProjectApproval       Intent = "project_approval"
	IntentProjectApprovalSearch Intent = "project_approval_search"
	IntentSkill                 Intent = "skill"
)

// intentHandler 是某个意图的处理逻辑。
// 新增意图 = 新增一个 Intent 常量 + 一个实现并注册。
type intentHandler interface {
	// Intent 返回该 handler 负责的意图标识（即注册表的分发键）。
	Intent() Intent
	// Handle 处理该意图的一轮请求。参数与 handleMessage 分发入口保持一致。
	Handle(ctx context.Context, c *gin.Context, req *AIChatRequest, agent *types.CustomAgent, tenantID uint64)
}

// intentRegistry 按 Intent 分发到对应的 intentHandler；未注册的意图由调用方兜底到 normal。
type intentRegistry struct {
	handlers map[Intent]intentHandler
}

// newIntentRegistry 创建空注册表。
func newIntentRegistry() *intentRegistry {
	return &intentRegistry{handlers: make(map[Intent]intentHandler)}
}

// register 将一个意图 handler 注册进注册表，以 handler.Intent() 为键。
func (r *intentRegistry) register(h intentHandler) {
	r.handlers[h.Intent()] = h
}

// resolve 返回指定意图对应的 handler，未命中返回 nil（由调用方兜底 normal）。
func (r *intentRegistry) resolve(intent Intent) intentHandler {
	return r.handlers[intent]
}

// searchIntentHandler 是搜索意图的适配器，委托给 AIChatHandler.handleSearchMessage。
type searchIntentHandler struct{ h *AIChatHandler }

func (s *searchIntentHandler) Intent() Intent { return IntentSearch }

func (s *searchIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	s.h.handleSearchMessage(ctx, c, req, agent, tenantID)
}

// normalIntentHandler 是默认意图（普通问答）的适配器，委托给 AIChatHandler.handleAgentTurn。
type normalIntentHandler struct{ h *AIChatHandler }

func (n *normalIntentHandler) Intent() Intent { return IntentNormal }

func (n *normalIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	n.h.handleAgentTurn(ctx, c, req, agent, tenantID)
}

// approvalIntentHandler 是签核意图的适配器，委托给 AIChatHandler.handleApprovalMessage。
type approvalIntentHandler struct{ h *AIChatHandler }

func (a *approvalIntentHandler) Intent() Intent { return IntentApproval }

func (a *approvalIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	a.h.handleApprovalMessage(ctx, c, req, agent, tenantID)
}

// approvalSearchIntentHandler 是签核任务筛选意图的适配器，委托给
// AIChatHandler.handleApprovalSearchMessage。
type approvalSearchIntentHandler struct{ h *AIChatHandler }

func (a *approvalSearchIntentHandler) Intent() Intent { return IntentApprovalSearch }

func (a *approvalSearchIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	a.h.handleApprovalSearchMessage(ctx, c, req, agent, tenantID)
}

// skillIntentHandler 是技能执行意图的适配器，委托给 AIChatHandler.handleSkillTurn。
type skillIntentHandler struct{ h *AIChatHandler }

func (s *skillIntentHandler) Intent() Intent { return IntentSkill }

func (s *skillIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	s.h.handleSkillTurn(ctx, c, req, agent, tenantID)
}

// projectApprovalIntentHandler 是项目任务汇报意图的适配器，委托给
// AIChatHandler.handleProjectApprovalMessage。
type projectApprovalIntentHandler struct{ h *AIChatHandler }

func (p *projectApprovalIntentHandler) Intent() Intent { return IntentProjectApproval }

func (p *projectApprovalIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	p.h.handleProjectApprovalMessage(ctx, c, req, agent, tenantID)
}

// projectApprovalSearchIntentHandler 是项目任务筛选意图的适配器，委托给
// AIChatHandler.handleProjectApprovalSearchMessage。
type projectApprovalSearchIntentHandler struct{ h *AIChatHandler }

func (p *projectApprovalSearchIntentHandler) Intent() Intent { return IntentProjectApprovalSearch }

func (p *projectApprovalSearchIntentHandler) Handle(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	p.h.handleProjectApprovalSearchMessage(ctx, c, req, agent, tenantID)
}

// handleMessage 通过意图分析智能体对消息进行分类、持久化意图，
// 然后经意图注册表分发到对应的处理逻辑。
func (h *AIChatHandler) handleMessage(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	// 会话在入口解析一次：页面回退、意图历史与意图落库共用，避免重复查询。
	// 消息请求可能省略 page（协议允许省略未变化字段），而意图分类与
	// search/approval 门控都依赖页面类型：回退最近一次 start 同步的页面，
	// 保证 processApproval 会话的 approval 判定不因省略 page 而失效。
	session, _ := h.getOrCreateSession(ctx, req.ConversationID, tenantID)
	if req.Page == nil && session != nil {
		if p, _, _, _, _ := h.loadStartContext(ctx, session.ID); p != nil {
			req.Page = p
		}
	}

	// 携带附件/图片的消息默认走 normal，且不做意图分类（「仅附件无文本」的
	// 消息无法分类）。三个例外：
	// - largeTable 页面（搜索开关开启）且消息带文本：附件/图片是条件生成的
	//   分析来源，是否搜索仍由意图模型判定，命中 search 时附件与图片随
	//   QARequest 注入搜索流程（见 uploadsGoThroughIntent）。
	// - 下方 skill 兜底（Excel 附件 + 转换诉求覆盖为 skill）。
	// - projectApproval 页面（项目任务汇报智能体支持图片/附件，如贴截图说明
	//   修改点）——带附件的回报请求仍做意图分类，命中 project_approval 时附件
	//   与图片随 QARequest 注入汇报流程。
	intent := IntentNormal
	classify := !req.hasUploads ||
		(req.Page != nil && req.Page.PageType == PageTypeProjectApproval) ||
		rawPayloadPresent(req.ProjectTaskItemData) ||
		h.uploadsGoThroughIntent(ctx, req, tenantID)
	if classify {
		// 最近对话只用于消解指代与省略；当前消息仍是分类主依据
		// （classifyIntent 会把当前消息放在提示词最后并标注「以此为准」）。
		history := h.loadIntentHistory(ctx, session, req.Message)
		var err error
		intent, err = h.classifyIntent(ctx, req.Message, req.Page, agent, history)
		if err != nil {
			logger.Warnf(ctx, "AI chat intent classification failed, defaulting to normal: %v", err)
			intent = IntentNormal
		}
	}

	// 技能意图兜底：带 Excel 附件且消息含转换诉求（网页/HTML/静态页等）时，
	// 确定性判为 skill，绕过意图模型分类（附件消息默认走 normal，见上）。
	// 该守卫不受页面类型限制，仅在 skill 开关开启时生效。
	if h.shouldSkill(ctx, req, tenantID) && looksLikeSkillRequest(req) {
		logger.Infof(ctx, "AI chat intent forced to skill (xlsx attachment + conversion keywords): %s", req.Message)
		intent = IntentSkill
	}

	// 提示词契约里「统计/图表/汇总」等分析类请求归 normal（产物是统计结果或
	// 图表，而非筛选后的记录列表），但意图模型对这类表述仍有概率误判为
	// search（同一句话多次分类结果不一致）。命中分析特征词时按确定性规则
	// 纠正，保证路由稳定。
	if intent == IntentSearch && looksLikeAnalysisRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected search->normal (analysis guard): %s", req.Message)
		intent = IntentNormal
	}

	// 同一分析类误判对 approval 同样存在：processApproval 页面上的统计请求
	// （如「统计任务数量」）会被页面语境带偏成 approval。签核动作类表述
	// （同意/提交/勾选清单等）不含分析特征词，不受该守卫影响。
	if intent == IntentApproval && looksLikeAnalysisRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected approval->normal (analysis guard): %s", req.Message)
		intent = IntentNormal
	}

	// approval_search 也有同样的页面语境偏移：processApproval 上的统计请求
	// （如「统计未签审任务数量」）可能被判成任务筛选。任务筛选的产物是任务
	// 列表，统计类表述不含列表诉求，按确定性规则纠正回 normal。
	if intent == IntentApprovalSearch && looksLikeAnalysisRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected approval_search->normal (analysis guard): %s", req.Message)
		intent = IntentNormal
	}

	// 项目签审两类意图同样受分析守卫保护：projectApproval 页面上的统计请求
	// （如「统计本月项目任务完成度」）产物是统计结果，不生成回报草案或任务列表。
	if intent == IntentProjectApproval && looksLikeAnalysisRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected project_approval->normal (analysis guard): %s", req.Message)
		intent = IntentNormal
	}
	if intent == IntentProjectApprovalSearch && looksLikeAnalysisRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected project_approval_search->normal (analysis guard): %s", req.Message)
		intent = IntentNormal
	}

	// 签核动作误判兜底：意图模型对 processApproval 页面上「帮我提交这四份
	// 任务」这类明确签核动作存在概率性判为 normal（同一句话多次分类结果
	// 不一致）。命中「明确任务指代/草案对象 + 签核动作」时按确定性规则纠正
	// 为 approval；分析/图表类请求与询问性表述不受影响。该守卫只在 approval
	// 门控开启且页面为 processApproval 时生效。
	if intent != IntentApproval &&
		h.shouldApprove(ctx, req, tenantID) &&
		!looksLikeAnalysisRequest(req.Message) &&
		looksLikeApprovalActionRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected %s->approval (approval action guard): %s", intent, req.Message)
		intent = IntentApproval
	}

	// 项目任务汇报动作误判兜底：与签核动作守卫同理，projectApproval 页面上
	// 「帮我提交这四份回报」「把当前任务的完成度更新为 60」这类明确汇报动作
	// 存在概率性判为 normal。命中「明确任务指代 + 汇报动作」时纠正为
	// project_approval。该守卫只在项目签审门控开启且页面为 projectApproval
	// 时生效。
	if intent != IntentProjectApproval &&
		h.shouldProjectApprove(ctx, req, tenantID) &&
		!looksLikeAnalysisRequest(req.Message) &&
		looksLikeProjectApprovalActionRequest(req.Message) {
		logger.Infof(ctx, "AI chat intent corrected %s->project_approval (project approval action guard): %s", intent, req.Message)
		intent = IntentProjectApproval
	}

	// 搜索开关：search 意图只在「开关开启 + 页面为 largeTable」时才走结构化搜索流程；
	// 否则回退 normal（singleData 等场景答案就在 itemdata 里，直接让 Agent 流式回答）。
	if intent == IntentSearch && !h.shouldSearch(ctx, req, tenantID) {
		intent = IntentNormal
	}

	// 签核开关：approval 意图只在「开关开启 + 页面为 processApproval」时才走
	// 签审草案流程；否则回退 normal（其他页面的误分类不产生签核草案）。
	if intent == IntentApproval && !h.shouldApprove(ctx, req, tenantID) {
		intent = IntentNormal
	}

	// 签核任务筛选开关：approval_search 意图只在「开关开启 + 页面为
	// processApproval」时才走任务筛选流程；否则回退 normal。
	if intent == IntentApprovalSearch && !h.shouldApprovalSearch(ctx, req, tenantID) {
		intent = IntentNormal
	}

	// 顶层 projectTask_itemData 是前端明确携带的项目任务汇报载荷：存在且
	// 开关开启时一律按 project_approval 处理，放在所有分析守卫之后，保证
	// 统计/汇总等表述也不会把汇报请求打回 normal——这类分析需求由汇报
	// 智能体直接在 message 里用 Markdown 给出结果（drafts 可为空）。
	// 不再依赖意图模型：模型对非 projectApproval 页面分类不稳定（同一句话
	// 一会儿 normal、一会儿 project_approval），曾导致整轮草案丢失。
	// skill 命中时保持 skill（Excel 转网页是另一类请求）。
	if intent != IntentSkill &&
		rawPayloadPresent(req.ProjectTaskItemData) &&
		h.shouldProjectApprove(ctx, req, tenantID) {
		if intent != IntentProjectApproval {
			logger.Infof(ctx, "AI chat intent forced to project_approval (projectTask_itemData present): %s", req.Message)
		}
		intent = IntentProjectApproval
	}

	// 项目任务汇报开关：project_approval 意图只在「开关开启 + 页面为
	// projectApproval」时才走回报草案流程；否则回退 normal。
	if intent == IntentProjectApproval && !h.shouldProjectApprove(ctx, req, tenantID) {
		intent = IntentNormal
	}

	// 项目任务筛选开关：project_approval_search 意图只在「开关开启 + 页面为
	// projectApproval」时才走任务筛选流程；否则回退 normal。
	if intent == IntentProjectApprovalSearch && !h.shouldProjectApprovalSearch(ctx, req, tenantID) {
		intent = IntentNormal
	}

	h.persistIntent(ctx, session, req, intent)

	// 意图注册表分发：新增意图无需改这里。
	handler := h.intents.resolve(intent)
	if handler == nil {
		// 未知意图兜底走智能体问答。
		handler = &normalIntentHandler{h: h}
	}
	handler.Handle(ctx, c, req, agent, tenantID)

	// 标题自动生成：仅在会话尚无标题时以首条用户消息为源生成一次，
	// 其余轮次/阶段不修改标题（见 title.go）。
	h.maybeGenerateSessionTitle(ctx, req, agent, tenantID)
}

// gatePage 返回意图门控使用的页面：优先当前请求的 page，缺失或页面类型为空
// 时回退最近一次 start 同步的页面。搜索/签核/任务筛选三个门控共用该回退逻辑，
// 保证省略 page 的后续消息仍按同一页面判断。
func (h *AIChatHandler) gatePage(ctx context.Context, req *AIChatRequest, tenantID uint64) *AIPageContext {
	if req.Page != nil && req.Page.PageType != "" {
		return req.Page
	}
	if session, err := h.getOrCreateSession(ctx, req.ConversationID, tenantID); err == nil && session != nil {
		if p, _, _, _, _ := h.loadStartContext(ctx, session.ID); p != nil {
			return p
		}
	}
	return req.Page
}

// shouldSearch 判断当前请求是否应走结构化搜索流程：
// 仅当 config 开启搜索开关、且页面类型为 largeTable 时返回 true。
// 页面优先取当前请求的 page，未携带时回退到 start 上下文里的 page。
func (h *AIChatHandler) shouldSearch(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	if h.config == nil || h.config.AIChat == nil || !h.config.AIChat.SearchEnabled {
		return false
	}
	page := h.gatePage(ctx, req, tenantID)
	return page != nil && page.PageType == "largeTable"
}

// uploadsGoThroughIntent 报告带附件/图片的请求是否仍交给意图模型分类：页面
// 为 largeTable 且搜索开关开启、消息带文本时成立。此时附件/图片是条件生成
// 的分析来源，是否搜索由意图模型判定，不因带上传而一律归 normal。仅附件无
// 文本的消息没有分类依据，仍走 normal。
func (h *AIChatHandler) uploadsGoThroughIntent(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	if strings.TrimSpace(req.Message) == "" {
		return false
	}
	return h.shouldSearch(ctx, req, tenantID)
}

// shouldApprove 判断当前请求是否应走签审草案流程：
// 仅当 config 开启签核开关、且页面类型为 processApproval 时返回 true。
// 页面优先取当前请求的 page，未携带时回退到 start 上下文里的 page。
func (h *AIChatHandler) shouldApprove(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	if h.config == nil || h.config.AIChat == nil || !h.config.AIChat.ApprovalEnabled {
		return false
	}
	page := h.gatePage(ctx, req, tenantID)
	return page != nil && page.PageType == PageTypeProcessApproval
}

// shouldApprovalSearch 判断当前请求是否应走签核任务筛选流程：
// 仅当 config 开启任务筛选开关、且页面类型为 processApproval 时返回 true。
// 页面优先取当前请求的 page，未携带时回退到 start 上下文里的 page。
func (h *AIChatHandler) shouldApprovalSearch(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	if h.config == nil || h.config.AIChat == nil || !h.config.AIChat.ApprovalSearchEnabled {
		return false
	}
	page := h.gatePage(ctx, req, tenantID)
	return page != nil && page.PageType == PageTypeProcessApproval
}

// shouldSkill 判断当前请求是否可走技能执行流程：仅当 config 开启 skill 开关时
// 返回 true。skill 意图不受页面类型限制（Excel 转网页可能发生在任意页面），
// 是否真正命中由 looksLikeSkillRequest 的附件+关键词判定。
func (h *AIChatHandler) shouldSkill(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	return h.config != nil && h.config.AIChat != nil && h.config.AIChat.SkillEnabled
}

// shouldProjectApprove 判断当前请求是否应走项目任务汇报流程：config 开启
// 项目签审开关，且页面类型为 projectApproval，或携带顶层 projectTask_itemData
// （其他页面类型下的项目任务汇报，数据经 projectTask_itemData 提供）。
// 页面优先取当前请求的 page，未携带时回退到 start 上下文里的 page。
func (h *AIChatHandler) shouldProjectApprove(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	if h.config == nil || h.config.AIChat == nil || !h.config.AIChat.ProjectApprovalEnabled {
		return false
	}
	page := h.gatePage(ctx, req, tenantID)
	if page != nil && page.PageType == PageTypeProjectApproval {
		return true
	}
	return rawPayloadPresent(req.ProjectTaskItemData)
}

// shouldProjectApprovalSearch 判断当前请求是否应走项目任务筛选流程：
// 仅当 config 开启项目任务筛选开关、且页面类型为 projectApproval 时返回 true。
// 页面优先取当前请求的 page，未携带时回退到 start 上下文里的 page。
func (h *AIChatHandler) shouldProjectApprovalSearch(ctx context.Context, req *AIChatRequest, tenantID uint64) bool {
	if h.config == nil || h.config.AIChat == nil || !h.config.AIChat.ProjectApprovalSearchEnabled {
		return false
	}
	page := h.gatePage(ctx, req, tenantID)
	return page != nil && page.PageType == PageTypeProjectApproval
}

// classifyIntent 使用意图分析智能体的系统提示词 + 模型（来自 ai_chat.intent_agent_id）
// 返回类型化的 Intent。若意图智能体未声明自身模型，则回退到 ai_chat.model_id，
// 再回退到主智能体的模型。
//
// history 是最近若干轮 user/assistant 纯文本，只用于消解指代与省略；
// 当前消息始终放在提示词最后并标注「以此为准」，避免历史覆盖当前明确指令。
//
// 模型输出被归一化后与已知意图比对：命中则返回对应 Intent，未命中回退 IntentNormal。
func (h *AIChatHandler) classifyIntent(
	ctx context.Context,
	message string,
	page *AIPageContext,
	mainAgent *types.CustomAgent,
	history []chat.Message,
) (Intent, error) {
	intentAgent, err := h.resolveIntentAgent(ctx)
	if err != nil {
		return "", err
	}

	modelID := intentAgent.Config.ModelID
	if modelID == "" && h.config != nil && h.config.AIChat != nil && h.config.AIChat.ModelID != "" {
		modelID = h.config.AIChat.ModelID
	}
	if modelID == "" && mainAgent != nil {
		modelID = mainAgent.Config.ModelID
	}
	chatModel, err := h.modelService.GetChatModel(ctx, modelID)
	if err != nil {
		return "", err
	}

	user := "用户消息：" + message
	if page != nil && page.PageType != "" {
		user += "\n页面类型：" + page.PageType
	}
	// 历史在前、当前消息在后：模型对末尾内容更敏感，且标题明确要求以
	// 当前消息为准。没有历史时保持原有单轮格式不变。
	if historyText := formatIntentHistory(history); historyText != "" {
		user = "【最近对话】（仅用于消解指代与省略，意图判断以【当前用户消息】为准；" +
			"历史中的请求不要在本轮重复执行）\n" +
			historyText +
			"\n\n【当前用户消息】（意图判断以此为准）\n" +
			user
	}
	resp, err := chatModel.Chat(ctx, []chat.Message{
		{Role: "system", Content: intentAgent.Config.SystemPrompt},
		{Role: "user", Content: user},
	}, &chat.ChatOptions{})
	if err != nil {
		return "", err
	}

	// 归一化模型输出，映射到已知意图；无法识别时回退 normal。
	key := strings.ToLower(strings.TrimSpace(resp.Content))
	switch key {
	case string(IntentSearch):
		return IntentSearch, nil
	case string(IntentApproval):
		return IntentApproval, nil
	case string(IntentApprovalSearch):
		return IntentApprovalSearch, nil
	case string(IntentProjectApproval):
		return IntentProjectApproval, nil
	case string(IntentProjectApprovalSearch):
		return IntentProjectApprovalSearch, nil
	case string(IntentSkill):
		return IntentSkill, nil
	default:
		return IntentNormal, nil
	}
}

// analysisKeywords 是分析/图表类请求的特征词，与意图提示词中归 normal 的
// 「数据分析与生成类任务」条款保持一致。列表刻意保守：只收无歧义的分析
// 词汇，避免把真正的筛选指令（如「筛选金额大于10万的单」）误纠正为 normal。
var analysisKeywords = []string{
	"统计", "汇总", "聚合", "计数", "求和", "平均值",
	"图表", "柱状", "饼图", "折线", "可视化", "报表",
	"画个", "画一", "生成图", "分布", "占比",
}

// looksLikeAnalysisRequest 判断消息是否为分析/图表类请求（按契约应走 normal
// 流）。仅在意图模型判为 search、approval 或 approval_search 时用于兜底
// 纠正，normal 判定不受影响。
func looksLikeAnalysisRequest(message string) bool {
	for _, kw := range analysisKeywords {
		if strings.Contains(message, kw) {
			return true
		}
	}
	return false
}

// approvalActionKeywords 是签核动作词。只有在同一句里出现明确任务指代或
// 明确的草案/签核对象时，才把 normal 纠正为 approval，避免把「提交按钮在
// 哪」这类咨询误判成执行动作。
var approvalActionKeywords = []string{
	"提交", "签核", "签审", "签署", "送审", "同意", "退回", "核准",
	"勾选", "填写", "保存", "暂存", "整理", "修改",
	"帮我签", "签了", "签一下",
}

// approvalTaskRefs 是「已经明确/已添加/当前选中」的任务指代。批量查找
// （所有/全部 + 类型/时间）不在此列，仍由 approval_search 处理。
var approvalTaskRefs = []string{
	"这1", "这2", "这3", "这4", "这四", "这三", "这两", "这一",
	"这几", "这些", "这张", "这份", "这笔", "这批", "这个任务",
	"当前", "选中", "已添加", "刚才", "上面", "上述", "以上",
}

// approvalExplicitActions 是无需任务指代也明确指向签核草案/签核动作的短语。
var approvalExplicitActions = []string{
	"提交草案", "提交签核", "保存草案", "暂存草案", "整理草案", "修改草案",
	"完成签核", "填写意见", "勾选清单", "保存填写", "暂存填写",
}

// approvalConsultationMarkers 是询问/解释/状态类表述的特征词；命中时保持
// normal，不把「提交/签核」等词当作执行动作。
var approvalConsultationMarkers = []string{
	"?", "？", "吗", "怎么", "如何", "为什么", "是什么", "什么意思", "什么",
	"能不能", "可不可以", "是否", "会不会", "在哪", "哪里", "按钮", "入口",
	"步骤", "流程", "方式", "提交后", "提交之后", "提交前", "标签", "状态",
	"进度", "情况", "记录", "历史", "原因", "影响", "后果", "区别", "含义",
	"意思", "作用", "哪些", "多少", "数量", "时间", "谁",
	// 过去时/完成态陈述不是执行请求（「把这四份任务都提交了」不受影响）。
	"已提交", "已经提交", "提交过", "已签核", "已经签核", "已同意",
	"已退回", "已核准", "已勾选", "已填写", "已保存", "已暂存", "提交人",
}

// looksLikeApprovalActionRequest 判断消息是否为 processApproval 页面上对
// 「已经明确/已添加/当前选中」任务的签核动作（提交/签核/同意/退回/勾选/
// 填写/保存/暂存等）。用于纠正意图模型把这类动作概率性判成 normal 的问题；
// 批量查找（所有ECO）、询问（怎么提交/提交后怎样）与分析类请求不命中。
func looksLikeApprovalActionRequest(message string) bool {
	for _, marker := range approvalConsultationMarkers {
		if strings.Contains(message, marker) {
			return false
		}
	}
	for _, phrase := range approvalExplicitActions {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	hasAction := false
	for _, verb := range approvalActionKeywords {
		if strings.Contains(message, verb) {
			hasAction = true
			break
		}
	}
	if !hasAction {
		return false
	}
	for _, ref := range approvalTaskRefs {
		if strings.Contains(message, ref) {
			return true
		}
	}
	return false
}

// projectApprovalActionKeywords 是项目任务汇报的动作词。只有在同一句里出现
// 明确任务指代或明确的回报/草案对象时，才把 normal 纠正为 project_approval。
var projectApprovalActionKeywords = []string{
	"回报", "汇报", "提交", "完成", "填写", "更新", "补充", "修改",
	"勾选", "保存", "暂存", "整理",
}

// projectApprovalExplicitActions 是无需任务指代也明确指向回报草案的动作短语。
var projectApprovalExplicitActions = []string{
	"提交回报", "提交汇报", "完成回报", "完成汇报", "生成回报", "生成汇报",
	"生成草案", "保存草案", "修改草案", "整理草案", "填写回报", "补充回报",
}

// looksLikeProjectApprovalActionRequest 判断消息是否为 projectApproval 页面上
// 对「已经明确/已添加/当前选中」项目任务的回报动作（生成/修改草案、填写
// 实际开始日/完成度/工作记录/工作说明、勾选任务等）。用于纠正意图模型把这
// 类动作概率性判成 normal 的问题；批量查找（所有ECO项目任务）、询问与分析
// 类请求不命中。任务指代复用签核的明确指代集合（这几/这些/当前/选中/已添加）。
func looksLikeProjectApprovalActionRequest(message string) bool {
	for _, marker := range approvalConsultationMarkers {
		if strings.Contains(message, marker) {
			return false
		}
	}
	for _, phrase := range projectApprovalExplicitActions {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	hasAction := false
	for _, verb := range projectApprovalActionKeywords {
		if strings.Contains(message, verb) {
			hasAction = true
			break
		}
	}
	if !hasAction {
		return false
	}
	for _, ref := range approvalTaskRefs {
		if strings.Contains(message, ref) {
			return true
		}
	}
	return false
}

// skillConversionKeywords 是「xlsx → 网页」转换诉求的特征词。用于附件消息的
// 确定性兜底：附件含 Excel 且消息命中这些词时判为 skill。列表刻意保守，只收
// 无歧义的转换诉求，避免把「帮我看下这个表」「汇总一下」等误判成转换。
var skillConversionKeywords = []string{
	"网页", "html", "静态页", "静态页面", "做成页面", "转成页面",
	"转成网页", "做成网页", "网页版", "网页报表", "html报表",
	"生成页面", "生成网页", "转html", "转成html", "做成html",
}

// excelFileExtensions 是会被视为 Excel 工作簿的附件扩展名（小写，含点）。
var excelFileExtensions = []string{".xlsx", ".xls", ".xlsm"}

// isExcelFile 判断文件名是否为 Excel 工作簿（不区分大小写）。
func isExcelFile(name string) bool {
	lower := strings.ToLower(name)
	for _, ext := range excelFileExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// looksLikeSkillConversion 判断消息是否为「xlsx → 网页」转换诉求。
func looksLikeSkillConversion(message string) bool {
	lower := strings.ToLower(message)
	for _, kw := range skillConversionKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// looksLikeSkillRequest 判断请求是否为技能执行请求：携带 Excel 附件且消息含
// 转换诉求。附件名取自原始请求（raw 附件信息在 handleMessage 阶段仍在，见
// attachments.go 的 processUploads 不清理 req.Attachments），不依赖已落存储的
// processedAttachments。
func looksLikeSkillRequest(req *AIChatRequest) bool {
	if req == nil || !req.hasInlineUploads() {
		return false
	}
	hasExcel := false
	for _, a := range req.Attachments {
		if isExcelFile(a.FileName) {
			hasExcel = true
			break
		}
	}
	if !hasExcel {
		return false
	}
	return looksLikeSkillConversion(req.Message)
}

// persistIntent 将分类得到的意图作为专用的 "intent" 消息存入消息表。
// 历史构建器只会消费 user/assistant 角色，因此该消息可查询但不会污染 LLM 上下文。
// session 由 handleMessage 入口统一解析；为空时跳过落库。
func (h *AIChatHandler) persistIntent(ctx context.Context, session *types.Session, req *AIChatRequest, intent Intent) {
	if session == nil {
		return
	}
	content, _ := json.Marshal(map[string]string{"intent": string(intent)})
	_, _ = h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:   session.ID,
		Role:        "intent",
		Content:     string(content),
		RequestID:   req.RequestID,
		IsCompleted: true,
		CreatedAt:   time.Now(),
	})
}
