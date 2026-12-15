package aichat

// 本文件是 ai_chat 接口的协议入口层：定义 Handler、构造函数、请求分发入口
// （Chat），以及被多个子流程共享的基础能力——智能体解析、会话创建、SSE 输出。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/handler/session"
	"github.com/Tencent/WeKnora/internal/infrastructure/docparser"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// defaultAIAgentID 是 WEKNORA_AI_AGENT_ID 未设置时使用的 OPLink 智能体 ID。
// 部署时可通过环境变量 WEKNORA_AI_AGENT_ID 覆盖。
const defaultAIAgentID = "6a188aae-b3fb-45c7-b59b-1d0a4620a113"

// inlineAIAgentID 是 ai_chat.agent 内联定义未声明 id 时使用的合成智能体 ID，
// 会随助手消息落库（messages.agent_id）。该 ID 不存在于 custom_agents 表，
// 仅用于标识「本轮由 config.yaml 内联定义的智能体驱动」。
const inlineAIAgentID = "ai-chat-inline-agent"

// inlineApprovalAgentID 是 ai_chat.approval 内联定义未声明 id 时使用的合成
// 智能体 ID，作用同 inlineAIAgentID，用于区分签核轮的驱动智能体。
const inlineApprovalAgentID = "ai-chat-approval-inline-agent"

// inlineSkillAgentID 是 ai_chat.skill 内联定义未声明 id 时使用的合成智能体 ID，
// 作用同 inlineAIAgentID，用于区分技能执行轮的驱动智能体。
const inlineSkillAgentID = "ai-chat-skill-inline-agent"

// inlineProjectApprovalAgentID 是 ai_chat.project_approval 内联定义未声明 id
// 时使用的合成智能体 ID，作用同 inlineAIAgentID，用于区分项目任务汇报轮的
// 驱动智能体。
const inlineProjectApprovalAgentID = "ai-chat-project-approval-inline-agent"

// AIChatHandler 实现自定义 /api/v1/ai/chat 协议。
// 它是协议入口 + 智能体解析/会话/SSE 输出等基础设施；意图分类与分发见 intent.go，
// 搜索流程见 search.go，Agent 执行见 agent_turn.go，start 流程见 start.go。
type AIChatHandler struct {
	sessionService     interfaces.SessionService
	messageService     interfaces.MessageService
	modelService       interfaces.ModelService
	customAgentService interfaces.CustomAgentService
	suggestionService  interfaces.MessageSuggestionService
	config             *config.Config

	// fileService / attachmentProcessor 支撑消息附件：图片落存储、文件
	// 保存与内容提取（复用官方会话接口的处理器），见 attachments.go。
	fileService         interfaces.FileService
	attachmentProcessor *session.AttachmentProcessor

	// temporaryDocuments 为内联附件建立 temporary document 记录（回填
	// MessageAttachment.ID），使 AgentQA 的沙箱 staging 能恢复存储 URL 并把
	// 原始文件（如 xlsx）复制进 /workspace/input。见 attachments.go。
	temporaryDocuments interfaces.TemporaryDocumentService

	// artifactCollector 在智能体回合结束后把沙箱产物（图表/文件）落盘并
	// 附到助手消息上，与官方 /agent-chat 流的完成处理保持同一套逻辑。
	// 可能为 nil（沙箱后端不支持会话文件系统），此时按“无产物”降级。
	artifactCollector *service.ArtifactCollector

	// intents 是意图注册表：意图分类结果 -> 对应处理逻辑（见 intent.go）。
	intents *intentRegistry

	// userService 解析 /ai/chat 的终端用户身份（X-External-User-ID）并在首次
	// 出现时创建虚拟账号；未携带时解析默认管理员（见 caller_identity.go）。
	userService interfaces.UserService

	// mu 保护 actions 的并发读写；actions 记录搜索任务待处理状态（见 search.go）。
	mu      sync.Mutex
	actions map[string]*pendingAction
}

// NewAIChatHandler 创建 AI 聊天处理器。
func NewAIChatHandler(
	sessionService interfaces.SessionService,
	messageService interfaces.MessageService,
	modelService interfaces.ModelService,
	customAgentService interfaces.CustomAgentService,
	suggestionService interfaces.MessageSuggestionService,
	artifactCollector *service.ArtifactCollector,
	fileService interfaces.FileService,
	documentReader interfaces.DocumentReader,
	imageResolver *docparser.ImageResolver,
	temporaryDocuments interfaces.TemporaryDocumentService,
	userService interfaces.UserService,
	cfg *config.Config,
) *AIChatHandler {
	h := &AIChatHandler{
		sessionService:     sessionService,
		messageService:     messageService,
		modelService:       modelService,
		customAgentService: customAgentService,
		suggestionService:  suggestionService,
		artifactCollector:  artifactCollector,
		fileService:        fileService,
		attachmentProcessor: session.NewAttachmentProcessor(
			fileService,
			documentReader,
			imageResolver,
			modelService,
		),
		temporaryDocuments: temporaryDocuments,
		userService:        userService,
		config:             cfg,
		intents:            newIntentRegistry(),
		actions:            make(map[string]*pendingAction),
	}
	// 意图注册：normal 作为默认/回退意图最先注册，search、approval、
	// approval_search、project_approval、project_approval_search、skill 其次。
	h.intents.register(&normalIntentHandler{h: h})
	h.intents.register(&searchIntentHandler{h: h})
	h.intents.register(&approvalIntentHandler{h: h})
	h.intents.register(&approvalSearchIntentHandler{h: h})
	h.intents.register(&projectApprovalIntentHandler{h: h})
	h.intents.register(&projectApprovalSearchIntentHandler{h: h})
	h.intents.register(&skillIntentHandler{h: h})
	return h
}

// Chat godoc
// @Summary      AI 自定义聊天
// @Description  自定义 AI 接口协议（OPLink），SSE 流式响应
// @Tags         AI
// @Accept       json
// @Produce      text/event-stream
// @Param        request  body      AIChatRequest           true  "AI 聊天请求"
// @Success      200      {object}  map[string]interface{}  "AI 聊天结果（SSE流）"
// @Failure      400      {object}  map[string]interface{}  "请求参数错误"
// @Security     Bearer
// @Security     ApiKeyAuth
// @Router       /ai/chat [post]
func (h *AIChatHandler) Chat(c *gin.Context) {
	ctx := c.Request.Context()

	var req AIChatRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if req.Version == "" {
		req.Version = AIProtocolVersion
	}
	if req.ConversationID == "" || req.RequestID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "conversationId and requestId are required"})
		return
	}
	// 前端可能只传 data_type 不传 type，统一在入口归一化，
	// 让 message/start/search_context 全部路径拿到一致的字段类型。
	normalizeSearchFields(req.SearchFields)

	tenantID := types.MustTenantIDFromContext(ctx)

	// API key 调用可携带终端用户身份（X-External-User-ID）：会话按该 users.id
	// 归属，未携带时归属默认系统管理员。Web 用户/渠道主体保持自己的作用域。
	ctx, err := h.applyCallerIdentity(c, ctx, tenantID)
	if err != nil {
		c.JSON(identityErrorStatus(err), gin.H{"error": err.Error()})
		return
	}

	agent, err := h.resolveAgent(ctx)
	if err != nil {
		h.setSSEHeaders(c)
		h.writeEvent(c, h.errorEvent(&req, err.Error()))
		return
	}

	// 内联附件只在 SSE 建立前处理：解码/配额/类型校验失败时还能返回干净的
	// 400（建立后只能以流内 error 帧报告），与官方会话接口的 pre-stream
	// 校验时机一致。处理结果挂在 req 的服务端字段上，由后续流程消费。
	if req.Type == AIRequestTypeMessage && req.hasInlineUploads() {
		if err := h.processUploads(ctx, &req, agent, tenantID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	h.setSSEHeaders(c)

	// 按请求 type 分发到协议阶段：start 建立会话上下文，message 进入意图分析 + 分发，
	// search_context 是搜索流程的第二阶段（前端回传搜索字段）。
	switch req.Type {
	case AIRequestTypeStart:
		h.handleStart(ctx, c, &req, tenantID)
	case AIRequestTypeMessage:
		h.handleMessage(ctx, c, &req, agent, tenantID)
	case AIRequestTypeSearchContext:
		h.handleSearchContext(ctx, c, &req, agent, tenantID)
	default:
		h.writeEvent(c, h.errorEvent(&req, "unknown type: "+req.Type))
	}
}

// resolveAgent 加载 OPLink 智能体，该智能体的系统提示词和模型驱动此端点。
// 解析顺序：config.yaml 内联定义 (ai_chat.agent) -> config.yaml (ai_chat.agent_id)
// -> 环境变量 WEKNORA_AI_AGENT_ID -> 内置默认值。内联定义存在时不查 custom_agents 表。
func (h *AIChatHandler) resolveAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil {
		if agent := h.agentFromInlineConfig(ctx, h.config.AIChat.Agent, inlineAIAgentID); agent != nil {
			return agent, nil
		}
	}
	id := defaultAIAgentID
	if h.config != nil && h.config.AIChat != nil && h.config.AIChat.AgentID != "" {
		id = h.config.AIChat.AgentID
	} else if env := strings.TrimSpace(os.Getenv("WEKNORA_AI_AGENT_ID")); env != "" {
		id = env
	}
	agent, err := h.customAgentService.GetAgentByID(ctx, id)
	if err != nil || agent == nil {
		return nil, fmt.Errorf("AI agent %s not found", id)
	}
	return agent, nil
}

// resolveApprovalAgent 加载用于签审草案生成的智能体（其系统提示词承载文档 3
// 的固定生成规则）。解析顺序：config.yaml 内联定义 (ai_chat.approval)
// -> ai_chat.approval_agent_id（custom_agents 表）-> 主智能体。
func (h *AIChatHandler) resolveApprovalAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil {
		if agent := h.agentFromInlineConfig(ctx, h.config.AIChat.Approval, inlineApprovalAgentID); agent != nil {
			return agent, nil
		}
		if h.config.AIChat.ApprovalAgentID != "" {
			agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.ApprovalAgentID)
			if err != nil || agent == nil {
				return nil, fmt.Errorf("approval agent %s not found", h.config.AIChat.ApprovalAgentID)
			}
			return agent, nil
		}
	}
	return h.resolveAgent(ctx)
}

// resolveApprovalSearchAgent 加载用于签核任务筛选的智能体（其系统提示词
// 承载 approval_search 意图的筛选规则）。解析顺序：
// ai_chat.approval_search_agent_id（custom_agents 表）-> 主智能体。
func (h *AIChatHandler) resolveApprovalSearchAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil && h.config.AIChat.ApprovalSearchAgentID != "" {
		agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.ApprovalSearchAgentID)
		if err != nil || agent == nil {
			return nil, fmt.Errorf("approval search agent %s not found", h.config.AIChat.ApprovalSearchAgentID)
		}
		return agent, nil
	}
	return h.resolveAgent(ctx)
}

// resolveSkillAgent 加载用于技能执行的智能体（其系统提示词承载 skill 意图的
// 技能运行契约）。解析顺序：config.yaml 内联定义 (ai_chat.skill)
// -> ai_chat.skill_agent_id（custom_agents 表）-> 主智能体。
func (h *AIChatHandler) resolveSkillAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil {
		if agent := h.agentFromInlineConfig(ctx, h.config.AIChat.Skill, inlineSkillAgentID); agent != nil {
			return agent, nil
		}
		if h.config.AIChat.SkillAgentID != "" {
			agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.SkillAgentID)
			if err != nil || agent == nil {
				return nil, fmt.Errorf("skill agent %s not found", h.config.AIChat.SkillAgentID)
			}
			return agent, nil
		}
	}
	return h.resolveAgent(ctx)
}

// resolveProjectApprovalAgent 加载用于项目任务汇报（回报草案生成）的智能体
// （其系统提示词承载项目签审协议文档 3 的固定生成规则，参考全文见
// PROJECT_APPROVAL_PROMPT.md）。解析顺序：config.yaml 内联定义
// (ai_chat.project_approval) -> ai_chat.project_approval_agent_id
// （custom_agents 表）-> 主智能体。
func (h *AIChatHandler) resolveProjectApprovalAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil {
		if agent := h.agentFromInlineConfig(ctx, h.config.AIChat.ProjectApproval, inlineProjectApprovalAgentID); agent != nil {
			return agent, nil
		}
		if h.config.AIChat.ProjectApprovalAgentID != "" {
			agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.ProjectApprovalAgentID)
			if err != nil || agent == nil {
				return nil, fmt.Errorf("project approval agent %s not found", h.config.AIChat.ProjectApprovalAgentID)
			}
			return agent, nil
		}
	}
	return h.resolveAgent(ctx)
}

// resolveProjectApprovalSearchAgent 加载用于项目任务筛选的智能体（其系统提示词
// 承载 project_approval_search 意图的筛选规则，参考全文见
// PROJECT_APPROVAL_SEARCH_PROMPT.md）。解析顺序：
// ai_chat.project_approval_search_agent_id（custom_agents 表）-> 主智能体。
func (h *AIChatHandler) resolveProjectApprovalSearchAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil && h.config.AIChat.ProjectApprovalSearchAgentID != "" {
		agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.ProjectApprovalSearchAgentID)
		if err != nil || agent == nil {
			return nil, fmt.Errorf("project approval search agent %s not found", h.config.AIChat.ProjectApprovalSearchAgentID)
		}
		return agent, nil
	}
	return h.resolveAgent(ctx)
}

// agentFromInlineConfig 把 config.yaml 的内联智能体定义（ai_chat.agent 或
// ai_chat.approval）构造成一次性的 *types.CustomAgent（不落库）。未配置内联
// 定义时返回 nil，由调用方回退到 agent_id 解析链。构造方式对齐内置智能体的
// buildAgentFromEntry：按请求 tenant 盖章、补默认值，从而正常走 AgentQA 的
// 检索租户与模型解析。fallbackID 是定义未声明 id 时使用的合成智能体 ID。
func (h *AIChatHandler) agentFromInlineConfig(ctx context.Context, def *config.AIChatAgentConfig, fallbackID string) *types.CustomAgent {
	if h.config == nil || h.config.AIChat == nil || def == nil {
		return nil
	}
	id := strings.TrimSpace(def.ID)
	if id == "" {
		id = fallbackID
	}
	tenantID, _ := types.TenantIDFromContext(ctx)
	agent := &types.CustomAgent{
		ID:          id,
		Name:        def.Name,
		Description: def.Description,
		TenantID:    tenantID,
		Config:      def.CustomAgentConfig,
	}
	agent.EnsureDefaults()
	return agent
}

// resolveIntentAgent 加载用于意图分类的意图分析智能体。
// 其 ID 来自 ai_chat.intent_agent_id（与主智能体使用同一张 custom_agents 表），
// 若未配置则回退到主智能体。
func (h *AIChatHandler) resolveIntentAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil && h.config.AIChat.IntentAgentID != "" {
		agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.IntentAgentID)
		if err != nil || agent == nil {
			return nil, fmt.Errorf("intent agent %s not found", h.config.AIChat.IntentAgentID)
		}
		return agent, nil
	}
	return h.resolveAgent(ctx)
}

// resolveSearchAgent 加载用于搜索条件生成的智能体。
// 其 ID 来自 ai_chat.search_agent_id（其 system_prompt 定义搜索规则），
// 若未配置则回退到主智能体。
func (h *AIChatHandler) resolveSearchAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil && h.config.AIChat.SearchAgentID != "" {
		agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.SearchAgentID)
		if err != nil || agent == nil {
			return nil, fmt.Errorf("search agent %s not found", h.config.AIChat.SearchAgentID)
		}
		return agent, nil
	}
	return h.resolveAgent(ctx)
}

// resolveRecommendAgent 加载专用的推荐智能体（ai_chat.recommend_agent_id），
// 若未配置则回退到主智能体。
func (h *AIChatHandler) resolveRecommendAgent(ctx context.Context) (*types.CustomAgent, error) {
	if h.config != nil && h.config.AIChat != nil && h.config.AIChat.RecommendAgentID != "" {
		agent, err := h.customAgentService.GetAgentByID(ctx, h.config.AIChat.RecommendAgentID)
		if err != nil || agent == nil {
			return nil, fmt.Errorf("recommend agent %s not found", h.config.AIChat.RecommendAgentID)
		}
		return agent, nil
	}
	return h.resolveAgent(ctx)
}

// applyModelOverride 返回一份应用了请求/配置模型覆盖的智能体副本。
// 优先级：请求体 model_id（须为 KnowledgeQA 类型）> ai_chat.model_id 配置
// > 智能体自身 model_id。覆盖只作用于本次请求（不写回 custom_agents 表）；
// 未指定覆盖值、或最终模型与智能体自身模型相同时，原样返回入参指针。
//
// 必须覆盖 Config.ModelID 而非只在 QARequest 上带 SummaryModelID：
// resolveChatModelID 会先校验智能体自身的 model_id 有效，智能体那个若失效
// 则在读到 SummaryModelID 之前就已报错。
func (h *AIChatHandler) applyModelOverride(
	ctx context.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
) *types.CustomAgent {
	if agent == nil {
		return nil
	}
	modelID := h.resolveModelID(ctx, req, agent)
	if modelID == "" || modelID == strings.TrimSpace(agent.Config.ModelID) {
		return agent
	}
	// Config 是值类型字段，浅拷贝即可获得独立的 ModelID；其中的切片仍与原对象
	// 共享，但此处只覆写一个字符串字段，不会写穿。
	clone := *agent
	clone.Config.ModelID = modelID
	return &clone
}

// requestModelID 返回请求体指定的 model_id，前提是它是可用的 KnowledgeQA 模型；
// 未指定或不可用时返回 ""（不可用时记日志，调用方按各自原有的优先级回退）。
func (h *AIChatHandler) requestModelID(ctx context.Context, req *AIChatRequest) string {
	if req == nil {
		return ""
	}
	mid := strings.TrimSpace(req.ModelID)
	if mid == "" {
		return ""
	}
	if h.isKnowledgeQAModel(ctx, mid) {
		return mid
	}
	logger.Warnf(ctx, "AI chat requested model_id %q is not a usable KnowledgeQA model; falling back", mid)
	return ""
}

// applyRequestModel 返回一份应用了请求体 model_id 的智能体副本，供对话主流程
// 之外的环节（开场与轮末的推荐问题、意图识别、条件生成、签审草案、项目任务
// 汇报）使用：调用方既然指定了模型，这一次请求的每一处模型调用就都用它。
//
// 与 applyModelOverride 不同，这里不做 ai_chat.model_id 配置层的覆盖：请求未
// 指定模型时，各专用智能体仍沿用自身的模型与回退顺序，原样返回入参指针。
func (h *AIChatHandler) applyRequestModel(
	ctx context.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
) *types.CustomAgent {
	if agent == nil {
		return nil
	}
	mid := h.requestModelID(ctx, req)
	if mid == "" || mid == strings.TrimSpace(agent.Config.ModelID) {
		return agent
	}
	clone := *agent
	clone.Config.ModelID = mid
	return &clone
}

// recommendAgentFor 返回推荐智能体，并应用请求体 model_id。开场与每一轮结束时
// 的推荐问题生成都经由它取智能体，保证同一次请求里的模型选择一致。
func (h *AIChatHandler) recommendAgentFor(
	ctx context.Context,
	req *AIChatRequest,
) (*types.CustomAgent, error) {
	agent, err := h.resolveRecommendAgent(ctx)
	if err != nil {
		return nil, err
	}
	return h.applyRequestModel(ctx, req, agent), nil
}

// resolveModelID 计算本次请求最终使用的对话模型 ID，优先级从高到低：
//  1. 请求体 model_id——须通过 GET /api/v1/models 校验为 KnowledgeQA 类型，
//     否则记日志并回退（前端从列表选择，非法值视为未指定，不中断请求）；
//  2. ai_chat.model_id 配置；
//  3. 智能体自身 model_id。
//
// 请求体 model_id 同时作用于对话之外的环节，见 applyRequestModel。
func (h *AIChatHandler) resolveModelID(
	ctx context.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
) string {
	if mid := h.requestModelID(ctx, req); mid != "" {
		return mid
	}
	if h.config != nil && h.config.AIChat != nil {
		if mid := strings.TrimSpace(h.config.AIChat.ModelID); mid != "" {
			return mid
		}
	}
	if agent != nil {
		return strings.TrimSpace(agent.Config.ModelID)
	}
	return ""
}

// isKnowledgeQAModel 校验 model_id 是否为当前空间可用的对话模型（KnowledgeQA）。
// modelService 不可用时放行，交由下游 GetChatModel 兜底报错。
func (h *AIChatHandler) isKnowledgeQAModel(ctx context.Context, modelID string) bool {
	if h.modelService == nil {
		return true
	}
	m, err := h.modelService.GetModelByID(ctx, modelID)
	if err != nil || m == nil {
		return false
	}
	return m.Type == types.ModelTypeKnowledgeQA
}

// getOrCreateSession 将不透明的 conversationId 映射到 WeKnora 会话，
// 首次使用时创建。会话所有者来自 SessionOwnerIDFromContext，与鉴权主体一致：
//   - Bearer 用户调用 -> 该用户的 users.id（Web 会话，仅本人可见）；
//   - X-API-Key 调用   -> "api_tenant_key:<租户>:<keyID>"，租户 Admin+
//     可在控制台「API 会话」桶查看全部机器会话。
//
// 归属不再由配置改写；若已存在的会话所有者不匹配（例如由早期错误合成用户
// 或已废弃的 session_owner_user_id 绑定产生），则就地修复为当前调用方作用域，
// 使后续每轮对话的带范围查找都能成功。
func (h *AIChatHandler) getOrCreateSession(
	ctx context.Context,
	conversationID string,
	tenantID uint64,
) (*types.Session, error) {
	ownerID := types.SessionOwnerIDFromContext(ctx)
	if session, err := h.sessionService.GetSessionByID(ctx, tenantID, conversationID); err == nil && session != nil {
		if session.UserID != ownerID {
			if err := h.sessionService.SetSessionOwnerID(ctx, tenantID, conversationID, ownerID); err == nil {
				session.UserID = ownerID
			}
		}
		return session, nil
	}
	return h.sessionService.CreateSession(ctx, &types.Session{
		ID:       conversationID,
		TenantID: tenantID,
		UserID:   ownerID,
	})
}

// setSSEHeaders 设置流式响应头。
func (h *AIChatHandler) setSSEHeaders(c *gin.Context) {
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
}

// writeEvent 以 `data: {json}\n\n` 格式序列化一个 AIEvent 事件。
func (h *AIChatHandler) writeEvent(c *gin.Context, ev AIEvent) {
	h.writeJSONEvent(c, ev)
}

// writeJSONEvent 以 `data: {json}\n\n` 格式序列化任意事件载荷。供携带专用
// 载荷结构的终止事件使用：project_approval_draft 的 approvalDrafts 与
// AIEvent 的流程签审草案字段同名不同构，且 encoding/json 会静默丢弃同结构
// 中的重名 tag 字段，因此该事件使用独立结构（projectApprovalDraftEvent）。
func (h *AIChatHandler) writeJSONEvent(c *gin.Context, payload interface{}) {
	b, _ := json.Marshal(payload)
	// Be explicit about the SSE event name. It is semantically equivalent to
	// omitting it ("message" is the SSE default), but makes this endpoint's
	// frames match the standard chat stream for raw SSE consumers.
	_, _ = c.Writer.WriteString("event: message\n" + "data: " + string(b) + "\n\n")
	c.Writer.Flush()
}

// errorEvent 构建一个终止性错误事件。可选的 code 是错误类别的机器可读标识
// （如 APPROVAL_DRAFT_ERROR），不传时与历史行为一致。
func (h *AIChatHandler) errorEvent(req *AIChatRequest, msg string, code ...string) AIEvent {
	ev := AIEvent{
		ID:             req.RequestID,
		ResponseType:   AIEventError,
		Version:        req.Version,
		Type:           AIEventError,
		ConversationID: req.ConversationID,
		RequestID:      req.RequestID,
		Content:        msg,
		Message:        msg,
		Done:           true,
		Data:           map[string]interface{}{"error": msg},
	}
	if len(code) > 0 && code[0] != "" {
		ev.Code = code[0]
		ev.Data["code"] = code[0]
	}
	return ev
}
