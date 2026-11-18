package aichat

// 本文件定义 projectApproval（项目签审）页面的协议类型：itemData 四数组结构、
// 项目回报配置、草案表单（工作任务/工作记录/工作产出/工作说明四区块），以及
// 按活动 + 回报人匹配配置与草案的解析助手。
// masterItem/approvalItem 等原始记录保持 RawMessage 原样透传给模型（含
// @aras.* 属性与空值，不做摘要）；仅参与绑定与校验的 approvalConfig /
// approvalDrafts 使用强类型。字段语义见项目签审协议文档（文档 2 §3、文档 3）。

import (
	"encoding/json"
)

// PageTypeProjectApproval 是项目签审页面的 page.pageType 标识。
const PageTypeProjectApproval = "projectApproval"

// 项目草案状态（协议文档 2 §7）：后端新生成只允许 editing；reported/
// completed/cancelled 由前端在业务操作结束后经下一次 message 报告，form 为 null。
const (
	ProjectApprovalStatusEditing   = "editing"
	ProjectApprovalStatusReported  = "reported"
	ProjectApprovalStatusCompleted = "completed"
	ProjectApprovalStatusCancelled = "cancelled"
)

// AIErrorCodeProjectApprovalDraft 是项目回报草案生成失败的错误类别标识。
const AIErrorCodeProjectApprovalDraft = "PROJECT_APPROVAL_DRAFT_ERROR"

// AIErrorCodeProjectApprovalTask 是项目任务筛选失败的错误类别标识。
const AIErrorCodeProjectApprovalTask = "PROJECT_APPROVAL_TASK_ERROR"

// ProjectApprovalData 是 projectApproval 页 itemData 载荷的四数组结构。
// masterItem 是用户明确添加的项目任务卡片；approvalConfig 每笔回报身份一份
// （activityId + reporterIdentityId 唯一）；approvalItem 是各活动完整原始详情
// 响应；approvalDrafts 是每笔最新人工编辑或结束标记。
type ProjectApprovalData struct {
	MasterItem     []json.RawMessage            `json:"masterItem"`
	ApprovalConfig []ProjectApprovalConfigEntry `json:"approvalConfig"`
	ApprovalItem   []json.RawMessage            `json:"approvalItem"`
	ApprovalDrafts []ProjectApprovalDraft       `json:"approvalDrafts"`
}

// parseProjectApprovalData 把 itemData 原文解析为四数组结构；空载荷返回空结构
// 而非 nil，调用方统一按「未提供该数组」处理。
func parseProjectApprovalData(raw json.RawMessage) (*ProjectApprovalData, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return &ProjectApprovalData{}, nil
	}
	var data ProjectApprovalData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	return &data, nil
}

// ProjectApprovalConfigEntry 是单笔回报身份的签审上下文：activityId +
// reporterIdentityId 唯一。assignmentId 是实际分派关系 ID，管理者无对应分派
// 时为 null。FieldProfiles/DeliverableRule/DeliverableItems 保留原始对象给模型
// 阅读（标签、类型、排序、物件元数据），代码只解析校验所需字段。
type ProjectApprovalConfigEntry struct {
	ActivityID         string                   `json:"activityId"`
	ReporterIdentityID string                   `json:"reporterIdentityId"`
	AssignmentID       *string                  `json:"assignmentId"`
	ReporterName       string                   `json:"reporterName"`
	Tasks              []ProjectTaskConfigEntry `json:"tasks"`
	FieldProfiles      json.RawMessage          `json:"fieldProfiles"`
	EditPolicy         *ProjectEditPolicy       `json:"editPolicy"`
	DeliverableRule    json.RawMessage          `json:"deliverableRule"`
	DeliverableItems   json.RawMessage          `json:"deliverableItems"`
	CurrentForm        *ProjectApprovalForm     `json:"currentForm"`
}

// ProjectTaskConfigEntry 是配置中的一条工作任务定义。is_required 等必选规则
// 保留原值（模型侧读取 itemData 原文），此结构只取校验所需字段。
type ProjectTaskConfigEntry struct {
	ID         string          `json:"id"`
	IsRequired json.RawMessage `json:"is_required"`
}

// ProjectEditPolicy 是本笔智能体填写白名单（editPolicy 1.0，协议文档 2 §4）：
// fields 是可修改的表单顶层字段，tables 按区块给出允许的行操作与字段路径。
// deliverables 区块 operations/fields 恒为空（产出只由前端维护）。
type ProjectEditPolicy struct {
	Version string                        `json:"version"`
	Fields  []string                      `json:"fields"`
	Tables  map[string]ProjectTablePolicy `json:"tables"`
}

// ProjectTablePolicy 是单个区块的行操作与字段白名单。
type ProjectTablePolicy struct {
	Operations []string `json:"operations"`
	Fields     []string `json:"fields"`
}

// ProjectApprovalForm 是草案的完整编辑表单（协议文档 2 §5）。operation 沿用
// 输入值（最终动作由人工核对决定）；percentComplete 为 0—100 数字，缺值为
// null；deliverables 保持前端最新数组原样，后端不修改。
type ProjectApprovalForm struct {
	Operation       string              `json:"operation"`
	ActualStart     string              `json:"actualStart"`
	PercentComplete *int                `json:"percentComplete"`
	CheckedTaskIDs  []string            `json:"checkedTaskIds"`
	Tasks           []ProjectTaskRow    `json:"tasks"`
	Records         []ProjectRecordRow  `json:"records"`
	Deliverables    []json.RawMessage   `json:"deliverables"`
	Comments        []ProjectCommentRow `json:"comments"`
}

// ProjectTaskRow 是表单里的一行工作任务。id 对应 Activity2 Task.@aras.id，
// 不新增或删除任务定义；action 仅已有任务改动时为 "update"。
type ProjectTaskRow struct {
	ID              string                 `json:"id"`
	Label           string                 `json:"label"`
	PercentComplete *int                   `json:"percentComplete"`
	DueDate         string                 `json:"dueDate"`
	Properties      map[string]interface{} `json:"properties,omitempty"`
	Action          string                 `json:"action,omitempty"`
}

// ProjectRecordRow 是表单里的一行工作记录。既有行保留真实 id、clientId 与
// 所属身份；新增行 id 为空、clientId 非空唯一、ownerIdentityId 为当前回报人、
// action 为 "add"；删除既有行保留原值并标记 "delete" + previousAction。
type ProjectRecordRow struct {
	ID              string                 `json:"id"`
	ClientID        string                 `json:"clientId"`
	OwnerIdentityID string                 `json:"ownerIdentityId"`
	Action          string                 `json:"action,omitempty"`
	PreviousAction  string                 `json:"previousAction,omitempty"`
	DateFrom        string                 `json:"dateFrom"`
	DateTo          string                 `json:"dateTo"`
	Hours           float64                `json:"hours"`
	Properties      map[string]interface{} `json:"properties,omitempty"`
}

// ProjectCommentRow 是表单里的一行工作说明，行身份规则与工作记录一致。
type ProjectCommentRow struct {
	ID              string `json:"id"`
	ClientID        string `json:"clientId"`
	OwnerIdentityID string `json:"ownerIdentityId"`
	Action          string `json:"action,omitempty"`
	PreviousAction  string `json:"previousAction,omitempty"`
	Date            string `json:"date"`
	Text            string `json:"text"`
}

// normalize 保证五个集合字段为非 nil 空切片（序列化为 [] 而非 null），
// checkedTaskIds 去重保持首次出现顺序；percentComplete 越界时钳制到 0—100。
// 返回自身便于链式调用。
func (f *ProjectApprovalForm) normalize() *ProjectApprovalForm {
	if f == nil {
		return nil
	}
	f.CheckedTaskIDs = normalizeProjectIDList(f.CheckedTaskIDs)
	if f.Tasks == nil {
		f.Tasks = []ProjectTaskRow{}
	}
	if f.Records == nil {
		f.Records = []ProjectRecordRow{}
	}
	if f.Deliverables == nil {
		f.Deliverables = []json.RawMessage{}
	}
	if f.Comments == nil {
		f.Comments = []ProjectCommentRow{}
	}
	if f.PercentComplete != nil {
		if *f.PercentComplete < 0 {
			v := 0
			f.PercentComplete = &v
		}
		if *f.PercentComplete > 100 {
			v := 100
			f.PercentComplete = &v
		}
	}
	return f
}

// normalizeProjectIDList 去重保持首次出现顺序，并保证非 nil 空切片。
func normalizeProjectIDList(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// ProjectApprovalDraft 是一份项目回报草案实例。draftId/revision/status 由
// 后端组装，模型不产出；编辑态携带完整 form，结束态 form 为 null。
type ProjectApprovalDraft struct {
	DraftID            string               `json:"draftId"`
	Revision           int                  `json:"revision"`
	ActivityID         string               `json:"activityId"`
	ReporterIdentityID string               `json:"reporterIdentityId"`
	AssignmentID       *string              `json:"assignmentId"`
	Status             string               `json:"status"`
	Form               *ProjectApprovalForm `json:"form"`
}

// ProjectTaskBinding 是项目任务的绑定标识：activityId 来自卡片 act_id，
// reporterIdentityId 来自与该活动匹配的 approvalConfig。同一活动的多个回报人
// 各自独立成笔，assignmentId 从配置取得（管理者可为 null）。
type ProjectTaskBinding struct {
	ActivityID         string  `json:"activityId"`
	ReporterIdentityID string  `json:"reporterIdentityId"`
	AssignmentID       *string `json:"assignmentId,omitempty"`
}

// parseMasterItemProjectBinding 从原始卡片提取活动 ID。卡片为 Aras 风格原始
// 对象：act_id 是活动 ID。act_id 缺失时返回 false，该笔按「缺少任务数据」
// 由模型澄清，不生成可操作草案。
func parseMasterItemProjectBinding(raw json.RawMessage) (string, bool) {
	var item struct {
		ActID string `json:"act_id"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return "", false
	}
	if item.ActID == "" {
		return "", false
	}
	return item.ActID, true
}

// matchConfig 返回与绑定标识（活动 + 回报人同时匹配）对应的回报上下文。
// 上下文缺失表示回报身份/必要资料未取得，不能生成可操作草案。
func (d *ProjectApprovalData) matchConfig(activityID, reporterIdentityID string) *ProjectApprovalConfigEntry {
	for i := range d.ApprovalConfig {
		cfg := &d.ApprovalConfig[i]
		if cfg.ActivityID == activityID && cfg.ReporterIdentityID == reporterIdentityID {
			return cfg
		}
	}
	return nil
}

// editingDraft 返回输入草案中处于 editing 状态、且绑定到指定活动+回报人的
// 草案。每个活动+回报人最多一份可编辑草案；命中时其 form 是该笔本轮人工
// 编辑的完整事实，各笔独立互不影响。
func (d *ProjectApprovalData) editingDraft(activityID, reporterIdentityID string) *ProjectApprovalDraft {
	for i := range d.ApprovalDrafts {
		dr := &d.ApprovalDrafts[i]
		if dr.Status == ProjectApprovalStatusEditing &&
			dr.ActivityID == activityID && dr.ReporterIdentityID == reporterIdentityID {
			return dr
		}
	}
	return nil
}
