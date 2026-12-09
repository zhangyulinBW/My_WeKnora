package aichat

// 本文件实现项目任务汇报意图（project_approval）的回报草案生成流程，与签核
// 草稿流程（approval.go）同构：项目签审智能体经 AgentQA 执行，最终答案不向
// 客户端流式输出，而是解析为「正文说明 + 草案」JSON，结构卡控后合并为一条
// project_approval_draft 事件（其后不追加 answer_done）。draftId/revision/
// status/任务绑定由后端代码组装与校验，模型只产出正文与 form。
//
// 区块合并语义（用户要求）：
//   - 工作任务/工作记录/工作说明：模型未提及（键省略/null）时后端保留输入
//     基线原值；明确输出时视为已按用户要求转化，整体采用（校验通过后）。
//   - 工作产出（deliverables）：模型永远不产出；后端保留基线数组，并把数据框
//     内平铺的 additionalItems、以及用户明确要求作为工作产出的当前页面记录
//     （start itemData 快照）自动追加为候选行。
//   - actualStart/percentComplete/checkedTaskIds：明确输出才覆盖，否则保留基线。
//   - operation：沿用输入值，模型不产出。
//
// 生成规则（协议文档 3）由项目签审智能体的系统提示词承载，参考全文见
// PROJECT_APPROVAL_PROMPT.md。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// projectApprovalModelOutput 是项目签审智能体的输出契约（project_approval_draft
// 事件的源头）：message 是给用户的正文说明；drafts 为 0..N 份，每份绑定一个
// 已添加任务（活动+回报人）；为空表示本轮纯正文回答（普通咨询或澄清）。
// draftId/revision/status/assignmentId 由后端组装，模型不产出。
type projectApprovalModelOutput struct {
	Message string                      `json:"message"`
	Drafts  []projectApprovalModelDraft `json:"drafts"`
}

// projectApprovalModelDraft 是模型产出的一份草案：绑定标识 + 表单区块。
// 绑定必须与某个已添加任务一致（validateProjectApprovalDrafts 卡控）。
type projectApprovalModelDraft struct {
	ActivityID         string                    `json:"activityId"`
	ReporterIdentityID string                    `json:"reporterIdentityId"`
	Form               *projectApprovalModelForm `json:"form"`
}

// projectApprovalModelForm 是模型产出的表单区块。区块键「未提及即省略」：
// 省略（缺键或 null）的区块由后端保留输入基线原值；明确输出的区块必须完整
// （按基线全量转化，不能只给改动行）。deliverables 不在此结构：基线由前端
// 维护，后端完整保留并追加自动生成的候选行。
type projectApprovalModelForm struct {
	ActualStart     *flexibleString     `json:"actualStart"`
	PercentComplete *flexibleInt        `json:"percentComplete"`
	CheckedTaskIDs  []string            `json:"checkedTaskIds"`
	Tasks           []ProjectTaskRow    `json:"tasks"`
	Records         []ProjectRecordRow  `json:"records"`
	Comments        []ProjectCommentRow `json:"comments"`
}

// parseProjectApprovalOutput 提取并解析模型输出的 JSON envelope（复用搜索流的
// JSON 对象提取，容忍代码块围栏等前后缀）。
func parseProjectApprovalOutput(content string) (*projectApprovalModelOutput, error) {
	jsonStr := extractJSONObject(content)
	var out projectApprovalModelOutput
	if err := json.Unmarshal([]byte(jsonStr), &out); err != nil {
		return nil, fmt.Errorf("decode project approval output JSON: %w", err)
	}
	return &out, nil
}

// projectTaskKey 是项目任务绑定的索引键：活动+回报人同时相等才是同一笔。
type projectTaskKey struct {
	activityID         string
	reporterIdentityID string
}

// projectTaskContext 是单个已添加任务的输入事实：活动+回报人绑定、匹配的
// 回报配置、该笔处于 editing 的输入草案。同一活动的多个回报人各自独立成笔。
type projectTaskContext struct {
	binding    ProjectTaskBinding
	cfg        *ProjectApprovalConfigEntry // nil 表示该笔回报身份/资料未取得
	inputDraft *ProjectApprovalDraft       // 该笔回传的 editing 草案（可无）
}

// projectTaskSet 按活动+回报人索引全部已添加任务的输入事实。同一绑定只保留
// 首次出现的配置（协议约定同一活动+回报人只保留一份配置）。
type projectTaskSet struct {
	tasks []*projectTaskContext
	index map[projectTaskKey]*projectTaskContext
}

// buildProjectTaskSet 以 masterItem 确定已添加活动，再逐份匹配 approvalConfig：
// 每份配置（活动+回报人）独立成笔，并配对各自的 editing 草案。act_id 缺失的
// 卡片与缺少回报身份的配置被跳过（由模型基于原始 itemData 在正文澄清）。
func buildProjectTaskSet(data *ProjectApprovalData) *projectTaskSet {
	set := &projectTaskSet{index: make(map[projectTaskKey]*projectTaskContext)}
	added := make(map[string]struct{})
	for _, raw := range data.MasterItem {
		actID, ok := parseMasterItemProjectBinding(raw)
		if !ok {
			continue
		}
		added[actID] = struct{}{}
	}
	for i := range data.ApprovalConfig {
		cfg := &data.ApprovalConfig[i]
		if cfg.ActivityID == "" || cfg.ReporterIdentityID == "" {
			continue
		}
		if _, ok := added[string(cfg.ActivityID)]; !ok {
			continue
		}
		key := projectTaskKey{activityID: string(cfg.ActivityID), reporterIdentityID: string(cfg.ReporterIdentityID)}
		if _, dup := set.index[key]; dup {
			continue
		}
		task := &projectTaskContext{
			binding: ProjectTaskBinding{
				ActivityID:         string(cfg.ActivityID),
				ReporterIdentityID: string(cfg.ReporterIdentityID),
				AssignmentID:       cfg.AssignmentID,
			},
			cfg:        cfg,
			inputDraft: data.editingDraft(string(cfg.ActivityID), string(cfg.ReporterIdentityID)),
		}
		set.tasks = append(set.tasks, task)
		set.index[key] = task
	}
	return set
}

// lookup 返回绑定到指定活动+回报人的任务上下文；nil 表示该绑定不在已添加
// 集合中。
func (s *projectTaskSet) lookup(activityID, reporterIdentityID string) *projectTaskContext {
	if s == nil {
		return nil
	}
	return s.index[projectTaskKey{activityID: activityID, reporterIdentityID: reporterIdentityID}]
}

// empty 报告是否没有任何可绑定的已添加任务。
func (s *projectTaskSet) empty() bool {
	return s == nil || len(s.tasks) == 0
}

// editingCount 返回携带 editing 输入草案的任务数（日志用）。
func (s *projectTaskSet) editingCount() int {
	n := 0
	for _, t := range s.tasks {
		if t.inputDraft != nil {
			n++
		}
	}
	return n
}

// projectTaskInputForm 返回该笔的输入基线表单：优先本轮回传的 editing 草案
// form（用户最新完整编辑），否则用匹配配置的 currentForm（首次生成初值）。
func projectTaskInputForm(task *projectTaskContext) *ProjectApprovalForm {
	if task == nil {
		return nil
	}
	if task.inputDraft != nil && task.inputDraft.Form != nil {
		return task.inputDraft.Form
	}
	if task.cfg != nil {
		return task.cfg.CurrentForm
	}
	return nil
}

// mergeProjectApprovalForm 把模型输出合并进输入基线：省略区块保留基线，
// 明确输出区块整体采用；operation 沿用输入值；deliverables 始终保留基线。
// 合并结果始终为完整表单（集合字段非 nil）。
func mergeProjectApprovalForm(model *projectApprovalModelForm, baseline *ProjectApprovalForm) *ProjectApprovalForm {
	out := &ProjectApprovalForm{
		Operation:      "report",
		ActualStart:    "",
		CheckedTaskIDs: []string{},
		Tasks:          []ProjectTaskRow{},
		Records:        []ProjectRecordRow{},
		Deliverables:   []json.RawMessage{},
		Comments:       []ProjectCommentRow{},
	}
	if baseline != nil {
		out.Operation = baseline.Operation
		if out.Operation == "" {
			out.Operation = "report"
		}
		out.ActualStart = baseline.ActualStart
		out.PercentComplete = baseline.PercentComplete
		out.CheckedTaskIDs = normalizeProjectIDList(baseline.CheckedTaskIDs)
		out.Tasks = append(out.Tasks, baseline.Tasks...)
		out.Records = append(out.Records, baseline.Records...)
		out.Deliverables = append(out.Deliverables, baseline.Deliverables...)
		out.Comments = append(out.Comments, baseline.Comments...)
	}
	if model != nil {
		if model.ActualStart != nil {
			out.ActualStart = flexibleString(strings.TrimSpace(string(*model.ActualStart)))
		}
		if model.PercentComplete != nil {
			out.PercentComplete = model.PercentComplete
		}
		if model.CheckedTaskIDs != nil {
			out.CheckedTaskIDs = normalizeProjectIDList(model.CheckedTaskIDs)
		}
		if model.Tasks != nil {
			out.Tasks = model.Tasks
		}
		if model.Records != nil {
			out.Records = model.Records
		}
		if model.Comments != nil {
			out.Comments = model.Comments
		}
		// 工作产出：忽略模型输出（结构中不存在该键），始终保留基线数组。
	}
	// previousAction 兜底：模型删除已有行时若漏传 previousAction，从输入基线
	// 同 ID 行补回删除前状态（优先基线 previousAction，为空时取基线 action
	// 原值）；基线中已有待删除行也借此恢复其原 previousAction。工作产出为
	// RawMessage 原样回传，无需处理。
	repairDeletedPreviousAction(out, baseline)
	return out.normalize()
}

// repairDeletedPreviousAction 补齐删除行缺失的 previousAction（协议回传规则）：
// action 为 "delete" 且 previousAction 为空的行，按输入基线同 ID 行推断删除前
// 状态——基线行已有 previousAction 则原样恢复（基线中已有的待删除行），否则
// 取基线行的 action 原值（"" 或 "update"）。基线中不存在对应行的不补，交给
// 校验流程处理。只处理工作记录与工作说明两个模块：工作任务行没有
// previousAction，工作产出由前端维护、RawMessage 原样回传。
func repairDeletedPreviousAction(out, baseline *ProjectApprovalForm) {
	if baseline == nil || out == nil {
		return
	}
	baseRecords := make(map[string]ProjectRecordRow, len(baseline.Records))
	for _, r := range baseline.Records {
		if r.ID != "" {
			baseRecords[string(r.ID)] = r
		}
	}
	for i := range out.Records {
		row := &out.Records[i]
		if row.Action != "delete" || row.PreviousAction != "" {
			continue
		}
		// 补齐优先级：基线行已有 previousAction（前端标记过删除）→ 原样恢复；
		// 基线行仍非 delete → 本轮新删除，previousAction 取基线 action 原值
		// （"" 或 "update"）；基线待删除行且 previousAction 为空 → 保持 ""
		// （前端合法标记，不臆造）。
		if base, ok := baseRecords[string(row.ID)]; ok {
			if base.PreviousAction != "" {
				row.PreviousAction = base.PreviousAction
			} else if base.Action != "delete" {
				row.PreviousAction = base.Action
			}
		}
	}
	baseComments := make(map[string]ProjectCommentRow, len(baseline.Comments))
	for _, c := range baseline.Comments {
		if c.ID != "" {
			baseComments[string(c.ID)] = c
		}
	}
	for i := range out.Comments {
		row := &out.Comments[i]
		if row.Action != "delete" || row.PreviousAction != "" {
			continue
		}
		if base, ok := baseComments[string(row.ID)]; ok {
			if base.PreviousAction != "" {
				row.PreviousAction = base.PreviousAction
			} else if base.Action != "delete" {
				row.PreviousAction = base.Action
			}
		}
	}
}

// assembleProjectApprovalDraft 用后端组装的标识（draftId/revision/status/
// 绑定）包裹合并后的 form。同一草案优化沿用 draftId 且 revision 递增；新实例
// revision 为 1。
func assembleProjectApprovalDraft(modelDraft projectApprovalModelDraft, task *projectTaskContext, generated []json.RawMessage) *ProjectApprovalDraft {
	form := mergeProjectApprovalForm(modelDraft.Form, projectTaskInputForm(task))
	appendGeneratedDeliverables(form, generated)
	d := &ProjectApprovalDraft{
		ActivityID:         flexibleString(task.binding.ActivityID),
		ReporterIdentityID: flexibleString(task.binding.ReporterIdentityID),
		AssignmentID:       task.binding.AssignmentID,
		Status:             ProjectApprovalStatusEditing,
		Form:               form,
	}
	if task.inputDraft != nil && task.inputDraft.DraftID != "" {
		d.DraftID = task.inputDraft.DraftID
		d.Revision = task.inputDraft.Revision + 1
	} else {
		d.DraftID = uuid.NewString()
		d.Revision = 1
	}
	return d
}

// assembleProjectApprovalDrafts 逐份组装模型草案：每份按活动+回报人匹配自己
// 的任务上下文，沿用该笔 editing 输入草案的 draftId（递增 revision）或创建新
// 实例（revision 1）。绑定不在已添加集合中的草案已被
// validateProjectApprovalDrafts 拦截，此处防御性跳过。产出行来源包括数据框内
// 平铺的 additionalItems 与当前页面记录 pageItem（singleData 当前单或用户明确
// 要求作为工作产出的页面记录）。
func assembleProjectApprovalDrafts(modelDrafts []projectApprovalModelDraft, tasks *projectTaskSet, additionalItems, pageItem json.RawMessage) []*ProjectApprovalDraft {
	drafts := make([]*ProjectApprovalDraft, 0, len(modelDrafts))
	covered := make(map[projectTaskKey]struct{}, len(modelDrafts))
	for _, md := range modelDrafts {
		task := tasks.lookup(md.ActivityID, md.ReporterIdentityID)
		if task == nil {
			continue
		}
		covered[projectTaskKey{
			activityID:         task.binding.ActivityID,
			reporterIdentityID: task.binding.ReporterIdentityID,
		}] = struct{}{}
		generated := buildGeneratedDeliverables(additionalItems, pageItem, task.binding.ReporterIdentityID)
		drafts = append(drafts, assembleProjectApprovalDraft(md, task, generated))
	}
	// 模型输出 drafts 为空（纯正文回答或重复提示）或只覆盖部分任务时，
	// 本轮未被改写的 editing 草案仍要回显：前端依赖 project_approval_draft
	// 保留/刷新草案卡，不能因为没有字段变更就返回空数组。
	if tasks != nil {
		for _, task := range tasks.tasks {
			if task == nil || task.inputDraft == nil {
				continue
			}
			key := projectTaskKey{
				activityID:         task.binding.ActivityID,
				reporterIdentityID: task.binding.ReporterIdentityID,
			}
			if _, ok := covered[key]; ok {
				continue
			}
			if d := echoProjectApprovalInputDraft(task); d != nil {
				drafts = append(drafts, d)
			}
		}
	}
	return drafts
}

// echoProjectApprovalInputDraft 原样回显一份本轮未被模型改写的 editing 草案。
// draftId/revision 保持前端回传值：本轮没有字段变更，不应制造新版本；
// 缺失时按新草案兜底，避免前端拿到空 draftId。表单优先使用 editing 草案
// 的完整 form，缺失时回退该笔的输入基线（currentForm）。
func echoProjectApprovalInputDraft(task *projectTaskContext) *ProjectApprovalDraft {
	if task == nil || task.inputDraft == nil {
		return nil
	}
	form := task.inputDraft.Form
	if form == nil {
		form = projectTaskInputForm(task)
	}
	if form == nil {
		return nil
	}
	d := *task.inputDraft
	if d.DraftID == "" {
		d.DraftID = uuid.NewString()
	}
	if d.Revision <= 0 {
		d.Revision = 1
	}
	d.Status = ProjectApprovalStatusEditing
	d.Form = form.normalize()
	return &d
}

// handleProjectApprovalMessage 处理项目任务汇报意图的消息：同步动态字段、
// 解析四数组、组装结构化上下文（含输入草案状态），随后以 AgentQA 驱动项目
// 签审智能体生成回报草案。该流程只在「项目签审开关开启 + 页面为
// projectApproval」时被触发（见 intent.go 的 shouldProjectApprove）。
func (h *AIChatHandler) handleProjectApprovalMessage(
	ctx context.Context,
	c *gin.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	// 主智能体参数仅保持 intentHandler 接口形状；汇报轮始终使用专用项目签审
	// 智能体（内联 → project_approval_agent_id → 主智能体）。

	projectAgent, err := h.resolveProjectApprovalAgent(ctx)
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, err.Error(), AIErrorCodeProjectApprovalDraft))
		return
	}

	session, err := h.getOrCreateSession(ctx, req.ConversationID, tenantID)
	if err != nil || session == nil {
		h.writeEvent(c, h.errorEvent(req, "failed to create session", AIErrorCodeProjectApprovalDraft))
		return
	}

	// 动态字段同步（整体替换语义）：携带新值时合并落库，省略时沿用旧值。
	h.syncProjectApprovalContext(ctx, session, req)
	if len(req.ItemData) == 0 || len(req.ApprovalTaskIndex) == 0 || len(req.AdditionalItems) == 0 || len(req.ProjectTaskItemData) == 0 {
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
			if len(req.ProjectTaskItemData) == 0 {
				req.ProjectTaskItemData = ac.ProjectTaskItemData
			}
		}
	}
	// start 阶段落库的 itemData 是项目任务汇报的会话快照：后续 message 通常
	// 不再重发（其他页面类型的汇报只带 projectTask_itemData 时尤其如此）。
	// 项目签审上下文比 start 快照新，故先由上下文回填，仍缺失时回退 start
	// 快照，保证回报与「当前页面作为工作产出」始终能读到 start 的页面数据。
	startPage, _, _, startItemData, _ := h.loadStartContext(ctx, session.ID)
	if len(req.ItemData) == 0 && rawPayloadPresent(startItemData) {
		req.ItemData = startItemData
	}
	page := req.Page
	if page == nil {
		page = startPage
		if page != nil {
			req.Page = page
		}
	}

	// 数据源：携带顶层 projectTask_itemData 时（其他页面类型）以它为准，
	// 否则沿用 itemData（projectApproval / 项目任务页面）。
	projectTaskData := rawPayloadPresent(req.ProjectTaskItemData)
	dataRaw := req.ItemData
	if projectTaskData {
		dataRaw = req.ProjectTaskItemData
	}

	// 当前页面记录作为产出候选：singleData 页面始终是候选（既有行为）；其他
	// 页面仅在用户明确要求「把当前页面/当前记录作为工作产出或交付物」时加入。
	// itemData 已在上面按「请求 > 项目签审上下文 > start 快照」回填，后续消息
	// 省略页面数据时仍能读到 start 的当前记录。
	pageItem := resolvePageItemDeliverable(page, projectTaskData, req.Message, req.ItemData)

	// itemData 结构无效属于数据错误，不能当「没有必填项」处理。
	data, err := parseProjectApprovalData(dataRaw)
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, "invalid itemData payload: "+err.Error(), AIErrorCodeProjectApprovalDraft))
		return
	}

	// 回报任务自己的交付物：数据框内平铺的 additionalItems/attachments/images
	// 优先（本任务自己的）；三个字段都未出现时，把本轮顶层公共额外资讯/文件/
	// 图片合成一份平铺写回数据框，即「绿框字段加到红框」。顶层字段仍按原逻辑
	// 作为通用背景与消息附件处理，二者互不混用。产出行只从数据框内
	// additionalItems 生成，避免把外部公共资料当成回报任务的交付物；
	// projectApproval 页面因此也能在用户上传交付物时生成候选行。
	reportDeliverables := resolveReportDeliverables(dataRaw, req)
	effectiveDataRaw := dataRaw
	if reportDeliverables != nil {
		if injected, injectErr := withFlatReportDeliverables(dataRaw, reportDeliverables); injectErr == nil {
			effectiveDataRaw = injected
		} else {
			logger.Warnf(ctx, "[ai-chat] inject flat report deliverables into itemData failed: %v", injectErr)
		}
	}
	var generatedItems json.RawMessage
	if reportDeliverables != nil {
		generatedItems = reportDeliverables.AdditionalItems
	}
	// 数据框交付物附件的提取内容直接内联进结构化上下文：quick-answer 汇报
	// 智能体不做工具循环，on_demand 附件（read_file）的内容模型消费不到，
	// 必须随 metadata 一次性给出，否则模型只能看到元数据而无法按内容填写。
	deliverableFiles := buildDeliverableFileContents(req.dataFrameAttachments())

	// 持久化用户消息，保证会话历史完整。projectApproval 页面的汇报请求允许
	// 携带图片/附件（见 intent.go 的路由例外），随用户消息持久化，多轮历史
	// 构建器可重新拼进上下文。
	if _, err := h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:           session.ID,
		Role:                "user",
		Content:             req.Message,
		RequestID:           req.RequestID,
		IsCompleted:         true,
		CreatedAt:           time.Now(),
		Images:              req.processedImages,
		Attachments:         req.processedAttachments,
		AIStructuredPayload: marshalAIChatRequestPayload(req),
	}); err != nil {
		h.writeEvent(c, h.errorEvent(req, "failed to persist user message: "+err.Error(), AIErrorCodeProjectApprovalDraft))
		return
	}

	// 绑定与输入事实：逐笔遍历已添加活动 -> 逐份回报身份成笔 -> 各自的
	// editing 草案（本轮人工编辑的完整事实）。
	tasks := buildProjectTaskSet(data)
	metadata := buildProjectApprovalMetadata(page, req.ApprovalTaskIndex, effectiveDataRaw, req.AdditionalItems, pageItem, tasks, deliverableFiles)

	// 与签核草稿流一致：优先使用项目签审 agent 自己配置的模型，
	// ai_chat.model_id 只在其未声明模型时兜底（经 QARequest.SummaryModelID）。
	qaModelID := ""
	if strings.TrimSpace(projectAgent.Config.ModelID) == "" &&
		h.config != nil && h.config.AIChat != nil {
		qaModelID = h.config.AIChat.ModelID
	}

	// 预创建助手消息：正文 + 组装后的草案 JSON 落库，后续轮次的优化能基于
	// 历史草案继续。
	assistantMsg, err := h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:     session.ID,
		Role:          "assistant",
		RequestID:     req.RequestID,
		IsCompleted:   false,
		CreatedAt:     time.Now(),
		AgentID:       projectAgent.ID,
		AgentTenantID: projectAgent.TenantID,
		ModelID:       projectAgent.Config.ModelID,
	})
	if err != nil {
		h.writeEvent(c, h.errorEvent(req, "failed to persist assistant message: "+err.Error(), AIErrorCodeProjectApprovalDraft))
		return
	}

	// Query 保持用户原始消息；结构化上下文经 Metadata 注入，由 AgentQA
	// 以 [用户提供的结构化上下文] 追加到智能体查询之后。
	qaReq := &types.QARequest{
		Session:            session,
		Query:              req.Message,
		AssistantMessageID: assistantMsg.ID,
		CustomAgent:        projectAgent,
		SummaryModelID:     qaModelID,
		WebSearchEnabled:   projectAgent.Config.WebSearchEnabled,
		// 附件/图片注入（同 normal 流程）：文档内容由 AgentQA 拼进 query；
		// 图片按模型视觉能力直传或以 VLM 描述降级。
		Attachments:      req.processedAttachments,
		ImageURLs:        req.imageURLs,
		ImageDescription: req.imageDescription,
		Metadata:         metadata,
	}
	logger.Infof(ctx, "[ai-chat] project approval draft via AgentQA: agent=%s model=%s addedTasks=%d editingDrafts=%d",
		projectAgent.ID, projectAgent.Config.ModelID, len(tasks.tasks), tasks.editingCount())

	bus := event.NewEventBus()
	done := make(chan struct{})
	base := newAIStreamTranslator(h, c, req, assistantMsg, session.TenantID, done)
	translator := newProjectApprovalDraftTranslator(base, &projectApprovalDraftDeps{
		h:               h,
		agent:           projectAgent,
		message:         req.Message,
		metadata:        metadata,
		lang:            detectReplyLanguage(req.Message),
		page:            page,
		itemData:        req.ItemData,
		additionalItems: req.AdditionalItems,
		generatedItems:  generatedItems,
		pageItem:        pageItem,
		tasks:           tasks,
	})
	translator.subscribe(bus)

	go func() {
		defer translator.close()
		// 装配失败在引擎创建前直接返回，需补发终止错误帧（同签核草稿流）。
		if err := h.sessionService.AgentQA(ctx, qaReq, bus); err != nil {
			t := translator
			if t.c.Request.Context().Err() == nil {
				t.writeMu.Lock()
				t.h.writeEvent(t.c, t.h.errorEvent(t.req, err.Error(), AIErrorCodeProjectApprovalDraft))
				t.writeMu.Unlock()
			}
		}
	}()

	select {
	case <-done:
	case <-c.Request.Context().Done():
	}
}

// buildProjectApprovalMetadata 组装项目回报草案生成的结构化上下文（与
// buildApprovalMetadata 注入方式一致）。代码只注入数据事实：页面、任务索引、
// itemData 原文（含草案结束标记）、additionalItems（额外资讯，数组或 JSON）、
// 当前页面记录 pageItem（singleData 当前单或用户要求作为工作产出的页面记录）、
// 全部已添加任务的绑定（activeTasks）与各自的 editing 草案（editingDrafts）；
// 任务指令与输出契约完全由项目签审 agent 的系统提示词定义，避免双份契约。
func buildProjectApprovalMetadata(
	page *AIPageContext,
	approvalTaskIndex json.RawMessage,
	itemData json.RawMessage,
	additionalItems json.RawMessage,
	pageItem json.RawMessage,
	tasks *projectTaskSet,
	deliverableFiles []projectDeliverableFile,
) types.JSON {
	activeTasks := make([]*ProjectTaskBinding, 0, len(tasks.tasks))
	editingDrafts := make([]*ProjectApprovalDraft, 0, len(tasks.tasks))
	for _, t := range tasks.tasks {
		activeTasks = append(activeTasks, &t.binding)
		if t.inputDraft != nil {
			editingDrafts = append(editingDrafts, t.inputDraft)
		}
	}
	payload := struct {
		Page              *AIPageContext           `json:"page,omitempty"`
		ApprovalTaskIndex json.RawMessage          `json:"approvalTaskIndex,omitempty"`
		ItemData          json.RawMessage          `json:"itemData,omitempty"`
		AdditionalItems   json.RawMessage          `json:"additionalItems,omitempty"`
		PageItem          json.RawMessage          `json:"pageItem,omitempty"`
		ActiveTasks       []*ProjectTaskBinding    `json:"activeTasks,omitempty"`
		EditingDrafts     []*ProjectApprovalDraft  `json:"editingDrafts,omitempty"`
		DeliverableFiles  []projectDeliverableFile `json:"deliverableFiles,omitempty"`
	}{
		Page:              page,
		ApprovalTaskIndex: approvalTaskIndex,
		ItemData:          itemData,
		AdditionalItems:   additionalItems,
		PageItem:          pageItem,
		ActiveTasks:       activeTasks,
		EditingDrafts:     editingDrafts,
		DeliverableFiles:  deliverableFiles,
	}
	b, _ := json.Marshal(payload)
	return types.JSON(b)
}

// projectApprovalDraftDeps 汇聚项目回报草案完成路径所需的依赖：纠正重试所需
// 的智能体与提示词材料，以及组装/校验草案所需的全部已添加任务输入事实。
type projectApprovalDraftDeps struct {
	h               *AIChatHandler
	agent           *types.CustomAgent // 项目签审智能体（未应用全局模型覆盖）
	message         string             // 用户原始请求
	metadata        types.JSON         // 主路径注入的结构化上下文（重试复用）
	lang            string
	page            *AIPageContext  // 页面（推荐问题生成上下文）
	itemData        json.RawMessage // itemData 原文（推荐问题生成上下文）
	additionalItems json.RawMessage // 顶层公共额外资讯（推荐问题上下文，不直接作为本笔交付物）
	generatedItems  json.RawMessage // 数据框平铺交付物的 additionalItems（产出行来源）
	pageItem        json.RawMessage // 当前页面记录（singleData 当前单或用户要求作为工作产出的页面记录）
	tasks           *projectTaskSet // 全部已添加任务的输入事实；空集合表示未添加任务
}

// repair 在模型输出违反输出契约（非 JSON、缺正文、草案结构违约）时，把
// 原提示词、违约输出与违约说明一并回传模型做一次纠正重试。裸调用没有
// 引擎侧渲染，系统提示词先手动过一遍占位符（current_time 等）。
func (d *projectApprovalDraftDeps) repair(ctx context.Context, badOutput string, problems []string) (*projectApprovalModelOutput, error) {
	chatModel, err := d.h.modelService.GetChatModel(ctx, d.agent.Config.ModelID)
	if err != nil {
		return nil, err
	}
	systemPrompt := types.RenderPromptPlaceholders(d.agent.Config.SystemPrompt, types.PlaceholderValues{
		"language": d.lang,
	})
	var sb strings.Builder
	sb.WriteString("你上一次的输出违反了输出契约：\n")
	for i, p := range problems {
		sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, p))
	}
	sb.WriteString("请严格按系统提示词定义的输出格式重新输出完整 JSON（必须包含 message；" +
		"若当前没有已添加任务或不满足生成条件，drafts 返回空数组），只输出一个纯 JSON 对象，禁止解释文字。")
	resp, err := chatModel.Chat(ctx, []chat.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: buildProjectApprovalPrompt(d.message, d.metadata, d.lang)},
		{Role: "assistant", Content: badOutput},
		{Role: "user", Content: sb.String()},
	}, &chat.ChatOptions{Temperature: 0.1})
	if err != nil {
		return nil, err
	}
	return parseProjectApprovalOutput(resp.Content)
}

// buildProjectApprovalPrompt 组装纠正重试所需的用户侧上下文（与主路径 Metadata
// 注入的内容一致），保证重试与主路径看到同一份事实。
func buildProjectApprovalPrompt(message string, metadata types.JSON, lang string) string {
	var sb strings.Builder
	sb.WriteString("[用户提供的结构化上下文]\n")
	sb.WriteString(string(metadata))
	sb.WriteString("\n\n用户请求：" + message)
	sb.WriteString("\n\n[回复语言：" + lang + "]")
	return sb.String()
}

// projectApprovalDraftTranslator 订阅智能体 EventBus：进度事件复用 normal 流的
// SSE 映射，最终答案仅本地累积，完成时走项目回报草案的解析/校验/合并/组装/
// 事件输出。
type projectApprovalDraftTranslator struct {
	*aiStreamTranslator
	deps *projectApprovalDraftDeps
}

func newProjectApprovalDraftTranslator(base *aiStreamTranslator, deps *projectApprovalDraftDeps) *projectApprovalDraftTranslator {
	return &projectApprovalDraftTranslator{aiStreamTranslator: base, deps: deps}
}

// projectApprovalDraftEvent 是 project_approval_draft 终止事件的载荷结构。
// 独立于 AIEvent 定义：其 approvalDrafts 是项目回报草案（协议文档 2 §6 的
// 帧格式），与流程签审 AIEvent.ApprovalDrafts 同名不同构，而 encoding/json
// 会静默丢弃同结构中的重名 tag 字段，因此必须使用独立结构序列化
// （经 handler.writeJSONEvent）。
type projectApprovalDraftEvent struct {
	Version        string                  `json:"version"`
	Type           string                  `json:"type"`
	ConversationID string                  `json:"conversationId"`
	RequestID      string                  `json:"requestId"`
	Message        string                  `json:"message,omitempty"`
	ApprovalDrafts []*ProjectApprovalDraft `json:"approvalDrafts,omitempty"`
	Suggestions    []AISuggestionItem      `json:"suggestions,omitempty"`
}

// subscribe 注册项目回报草案流程的事件映射：最终答案解析为「正文 + 草案」
// envelope，结构卡控（违约先纠正重试一次），后端合并基线、组装 draftId/
// revision/status 后落库助手消息，并发出单条 project_approval_draft 终止事件。
func (t *projectApprovalDraftTranslator) subscribe(bus *event.EventBus) {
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
		logger.Infof(ctx, "[ai-chat] project approval draft model output: %s", final)

		// 契约校验：可解析、正文非空、草案结构合法。违约时回传违约输出
		// 做一次纠正重试，仍违约则按契约违约报错（不发出不可用草案）。
		result, parseErr := parseProjectApprovalOutput(final)
		problems := projectApprovalOutputProblems(result, parseErr, t.deps.tasks)
		if len(problems) > 0 {
			repaired, repairErr := t.deps.repair(ctx, final, problems)
			if repairErr != nil {
				logger.Warnf(ctx, "[ai-chat] project approval draft repair failed: %v", repairErr)
			} else if repairedProblems := projectApprovalOutputProblems(repaired, nil, t.deps.tasks); len(repairedProblems) == 0 {
				result = repaired
				problems = nil
			} else {
				problems = repairedProblems
			}
		}

		// 组装草案：绑定/状态/版本由代码决定，每份草案按活动+回报人匹配自己
		// 任务的输入基线（未提及区块保留、已提及区块转化），沿用 draftId 递增
		// revision 或新建实例；模型输出 drafts 为空时回显本轮已有的 editing
		// 草案（纯正文回答/重复提示不得让前端丢失草案卡）。
		var drafts []*ProjectApprovalDraft
		if len(problems) == 0 {
			drafts = assembleProjectApprovalDrafts(result.Drafts, t.deps.tasks, t.deps.generatedItems, t.deps.pageItem)
		}

		// 落库助手消息只存正文纯文本：envelope JSON 仅在事件里交付（同签核
		// 草稿流，避免 normal 意图模仿 JSON 输出）。多轮优化不依赖历史里的
		// 草案 JSON：前端按规格把正在编辑的草案经 itemData.approvalDrafts 回传。
		persisted := final
		if len(problems) == 0 {
			persisted = result.Message
		}
		updateCtx := context.WithValue(context.WithoutCancel(ctx), types.TenantIDContextKey, t.tenantID)
		t.asstMsg.Content = persisted
		if steps, ok := data.AgentSteps.([]types.AgentStep); ok {
			t.asstMsg.AgentSteps = agenttools.SanitizeAgentStepsForStorage(steps)
		}
		t.asstMsg.IsCompleted = true
		t.asstMsg.UpdatedAt = time.Now()
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist assistant message %s: %v", t.asstMsg.ID, err)
		}

		if len(problems) > 0 {
			msg := "project approval draft output violates the contract: " + strings.Join(problems, "；")
			// 客户端断开后不再写入已结束的响应（write 直连路径需自带与
			// aiStreamTranslator.write 相同的守卫）。
			if t.c.Request.Context().Err() == nil {
				t.writeMu.Lock()
				t.h.writeEvent(t.c, t.h.errorEvent(t.req, msg, AIErrorCodeProjectApprovalDraft))
				t.writeMu.Unlock()
			}
			t.close()
			return nil
		}

		// 与签核草稿一致：基于会话数据与本轮正文生成本轮推荐问题，随事件返回。
		var suggestions []AISuggestionItem
		if recommendAgent, rerr := t.h.resolveRecommendAgent(ctx); rerr == nil {
			if s, serr := t.h.generateRecommendQuestions(ctx, recommendAgent, t.deps.page, nil, nil, t.deps.itemData, t.deps.additionalItems, result.Message); serr == nil {
				suggestions = s
			}
		}

		// 终止事件结构化载荷落库：草案 JSON 只在这里持久化（Content 保持
		// 正文纯文本不变），供官方历史接口回放草案卡片。放在契约校验与草案
		// 组装之后，违约/错误轮次不会留下不可用草案的载荷。草案只写
		// approvalDrafts 协议标准键（与实时流同键），不再写兼容键。
		payloadDrafts := marshalDraftsField(drafts)
		t.asstMsg.AIStructuredPayload = marshalAIChatEventPayload(&AIChatEventPayload{
			Intent:         string(IntentProjectApproval),
			EventType:      AIEventProjectApprovalDraft,
			ApprovalDrafts: payloadDrafts,
			Suggestions:    suggestions,
		})
		if err := t.h.messageService.UpdateMessage(updateCtx, t.asstMsg); err != nil {
			logger.Warnf(ctx, "failed to persist ai chat payload for message %s: %v", t.asstMsg.ID, err)
		}

		// 单条 project_approval_draft 终止事件：正文说明复用 message 字段，草案在
		// approvalDrafts 数组（协议文档 2 §6），推荐问题在 suggestions；其后
		// 不追加 answer_done，也不回显请求侧数据。载荷结构独立于 AIEvent
		// （见 projectApprovalDraftEvent 注释）。
		if t.c.Request.Context().Err() != nil {
			t.close()
			return nil
		}
		t.writeMu.Lock()
		t.h.writeJSONEvent(t.c, projectApprovalDraftEvent{
			Version:        t.req.Version,
			Type:           AIEventProjectApprovalDraft,
			ConversationID: t.req.ConversationID,
			RequestID:      t.req.RequestID,
			Message:        result.Message,
			ApprovalDrafts: drafts,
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
		t.writeMu.Lock()
		t.h.writeEvent(t.c, t.h.errorEvent(t.req, data.Error, AIErrorCodeProjectApprovalDraft))
		t.writeMu.Unlock()
		t.close()
		return nil
	})
}

// projectApprovalOutputProblems 汇总一次模型输出的全部契约问题：解析失败、
// 正文缺失、草案结构违约（validateProjectApprovalDrafts）。空切片表示可用。
func projectApprovalOutputProblems(result *projectApprovalModelOutput, parseErr error, tasks *projectTaskSet) []string {
	if parseErr != nil || result == nil {
		return []string{"输出不是合法的 JSON envelope：" + fmt.Sprintf("%v", parseErr)}
	}
	var problems []string
	if strings.TrimSpace(result.Message) == "" {
		problems = append(problems, "缺少必需的 message 字段（给用户的正文说明）")
	}
	problems = append(problems, validateProjectApprovalDrafts(result.Drafts, tasks)...)
	return problems
}
