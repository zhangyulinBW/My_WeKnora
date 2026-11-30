package aichat

// 本文件定义 projectApproval（项目签审）页面的协议类型：itemData 四数组结构、
// 项目回报配置、草案表单（工作任务/工作记录/工作产出/工作说明四区块），以及
// 按活动 + 回报人匹配配置与草案的解析助手。
// masterItem/approvalItem 等原始记录保持 RawMessage 原样透传给模型（含
// @aras.* 属性与空值，不做摘要）；仅参与绑定与校验的 approvalConfig /
// approvalDrafts 使用强类型。
//
// 前端实际数据里同一字段存在多种编码（Aras 对象引用 {"#text": ...} 与纯
// 字符串/数字并存），因此 ID、日期、数值字段统一使用 flexibleString /
// flexibleInt / flexibleFloat 容错解析，不限定单一格式。
// 字段语义见项目签审协议文档（文档 2 §3、文档 3）。

import (
	"encoding/json"
	"strconv"
	"strings"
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

// flexibleString 兼容三种编码的字符串：JSON 字符串、JSON 数字、Aras 对象
// 引用（优先 "#text"，其次 "@aras.id"）。null 或空解析为空字符串。
// 序列化时始终输出字符串。
type flexibleString string

// UnmarshalJSON 实现容错解析：依次尝试字符串、数字、对象引用。
func (f *flexibleString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == `""` {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = flexibleString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexibleString(n.String())
		return nil
	}
	var ref struct {
		Text string `json:"#text"`
		ID   string `json:"@aras.id"`
	}
	if err := json.Unmarshal(data, &ref); err == nil {
		if ref.Text != "" {
			*f = flexibleString(ref.Text)
		} else {
			*f = flexibleString(ref.ID)
		}
		return nil
	}
	// 其他异型值（数组等）按空值处理：单字段异常不应拖垮整条记录的解析。
	*f = ""
	return nil
}

// flexibleInt 兼容整数、浮点数与数字字符串（如 "60"）三种编码的整数；
// null/空解析为 0。序列化时始终输出数字。
type flexibleInt int

// UnmarshalJSON 实现容错解析：依次尝试整数、浮点数、数字字符串。
func (f *flexibleInt) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == `""` {
		*f = 0
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexibleInt(n)
		return nil
	}
	var fl float64
	if err := json.Unmarshal(data, &fl); err == nil {
		*f = flexibleInt(fl)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			*f = flexibleInt(v)
			return nil
		}
	}
	*f = 0
	return nil
}

// flexibleFloat 兼容数字与数字字符串（如 "8.5"）两种编码的数值；
// null/空解析为 0。序列化时始终输出数字。
type flexibleFloat float64

// UnmarshalJSON 实现容错解析：依次尝试数字、数字字符串。
func (f *flexibleFloat) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == `""` {
		*f = 0
		return nil
	}
	var n float64
	if err := json.Unmarshal(data, &n); err == nil {
		*f = flexibleFloat(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			*f = flexibleFloat(v)
			return nil
		}
	}
	*f = 0
	return nil
}

// ProjectApprovalData 是 projectApproval 页 itemData 载荷的四数组结构。
// masterItem 是用户明确添加的项目任务卡片；approvalConfig 每笔回报身份一份
// （activityId + reporterIdentityId 唯一）；approvalItem 是各活动完整原始详情
// 响应；approvalDrafts 是每笔最新人工编辑或结束标记。
//
// AdditionalItems / Attachments / Images 是回报任务自己的交付物，平铺在数据
// 框内（与请求顶层同名字段相互独立）：数据框内的 additionalItems 是本任务
// 自己的额外资讯/产出物件，attachments/images 是本任务自己的文件与图片元数据。
// 回报流程优先读取数据框内的字段；顶层同名字段只作通用背景（顶层原文仍按原
// 逻辑注入）。三个平铺字段都未出现时，后端会把顶层公共字段复制一份平铺进来。
type ProjectApprovalData struct {
	MasterItem     []json.RawMessage            `json:"masterItem"`
	ApprovalConfig []ProjectApprovalConfigEntry `json:"approvalConfig"`
	ApprovalItem   []json.RawMessage            `json:"approvalItem"`
	ApprovalDrafts []ProjectApprovalDraft       `json:"approvalDrafts"`
	// 任务自己的交付物（平铺字段，不是包装对象）。
	AdditionalItems json.RawMessage `json:"additionalItems,omitempty"`
	Attachments     json.RawMessage `json:"attachments,omitempty"`
	Images          json.RawMessage `json:"images,omitempty"`
}

// projectReportDeliverables 是数据框内平铺交付物字段在代码内部的聚合形态，
// 仅用于传递与归一化，不会序列化成任何包装键。
type projectReportDeliverables struct {
	AdditionalItems json.RawMessage
	Attachments     json.RawMessage
	Images          json.RawMessage
}

// present 报告平铺字段内是否至少有一类交付物载荷。
func (d *projectReportDeliverables) present() bool {
	return d != nil && (rawPayloadPresent(d.AdditionalItems) ||
		rawPayloadPresent(d.Attachments) || rawPayloadPresent(d.Images))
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
	ActivityID         flexibleString           `json:"activityId"`
	ReporterIdentityID flexibleString           `json:"reporterIdentityId"`
	AssignmentID       *flexibleString          `json:"assignmentId"`
	ReporterName       string                   `json:"reporterName"`
	Tasks              []ProjectTaskConfigEntry `json:"tasks"`
	FieldProfiles      json.RawMessage          `json:"fieldProfiles"`
	EditPolicy         *ProjectEditPolicy       `json:"editPolicy"`
	DeliverableRule    json.RawMessage          `json:"deliverableRule"`
	DeliverableItems   json.RawMessage          `json:"deliverableItems"`
	CurrentForm        *ProjectApprovalForm     `json:"currentForm"`
}

// ProjectTaskConfigEntry 是配置中的一条工作任务定义。前端可能传原始 Aras
// 对象（id 为 {"#text": ...} 引用）或已拍平的字符串，id 用 flexibleString
// 容错；is_required 等必选规则保留原值（模型侧读取 itemData 原文），此结构
// 只取校验所需字段。
type ProjectTaskConfigEntry struct {
	ID         flexibleString  `json:"id"`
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
	ActualStart     flexibleString      `json:"actualStart"`
	PercentComplete *flexibleInt        `json:"percentComplete"`
	CheckedTaskIDs  []string            `json:"checkedTaskIds"`
	Tasks           []ProjectTaskRow    `json:"tasks"`
	Records         []ProjectRecordRow  `json:"records"`
	Deliverables    []json.RawMessage   `json:"deliverables"`
	Comments        []ProjectCommentRow `json:"comments"`
}

// ProjectTaskRow 是表单里的一行工作任务。id 对应 Activity2 Task.@aras.id，
// 不新增或删除任务定义；action 仅已有任务改动时为 "update"。
type ProjectTaskRow struct {
	ID              flexibleString         `json:"id"`
	Label           string                 `json:"label"`
	PercentComplete *flexibleInt           `json:"percentComplete"`
	DueDate         flexibleString         `json:"dueDate"`
	Properties      map[string]interface{} `json:"properties"`
	Action          string                 `json:"action"`
}

// ProjectRecordRow 是表单里的一行工作记录。既有行保留真实 id、clientId 与
// 所属身份；新增行 id 为空、clientId 非空唯一、ownerIdentityId 为当前回报人、
// action 为 "add"；删除既有行保留原值并标记 "delete" + previousAction。
type ProjectRecordRow struct {
	ID              flexibleString         `json:"id"`
	ClientID        flexibleString         `json:"clientId"`
	OwnerIdentityID flexibleString         `json:"ownerIdentityId"`
	Action          string                 `json:"action"`
	PreviousAction  string                 `json:"previousAction"`
	DateFrom        flexibleString         `json:"dateFrom"`
	DateTo          flexibleString         `json:"dateTo"`
	Hours           flexibleFloat          `json:"hours"`
	Properties      map[string]interface{} `json:"properties"`
}

// ProjectCommentRow 是表单里的一行工作说明，行身份规则与工作记录一致。
// Properties 保留前端行上的其他扩展属性原样。
type ProjectCommentRow struct {
	ID              flexibleString         `json:"id"`
	ClientID        flexibleString         `json:"clientId"`
	OwnerIdentityID flexibleString         `json:"ownerIdentityId"`
	Action          string                 `json:"action"`
	PreviousAction  string                 `json:"previousAction"`
	Date            flexibleString         `json:"date"`
	Text            string                 `json:"text"`
	Properties      map[string]interface{} `json:"properties"`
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
	for i := range f.Tasks {
		if f.Tasks[i].Properties == nil {
			f.Tasks[i].Properties = map[string]interface{}{}
		}
	}
	for i := range f.Records {
		if f.Records[i].Properties == nil {
			f.Records[i].Properties = map[string]interface{}{}
		}
	}
	for i := range f.Comments {
		if f.Comments[i].Properties == nil {
			f.Comments[i].Properties = map[string]interface{}{}
		}
	}
	if f.PercentComplete != nil {
		if *f.PercentComplete < 0 {
			v := flexibleInt(0)
			f.PercentComplete = &v
		}
		if *f.PercentComplete > 100 {
			v := flexibleInt(100)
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
	ActivityID         flexibleString       `json:"activityId"`
	ReporterIdentityID flexibleString       `json:"reporterIdentityId"`
	AssignmentID       *flexibleString      `json:"assignmentId"`
	Status             string               `json:"status"`
	Form               *ProjectApprovalForm `json:"form"`
}

// ProjectTaskBinding 是项目任务的绑定标识：activityId 来自卡片 act_id，
// reporterIdentityId 来自与该活动匹配的 approvalConfig。同一活动的多个回报人
// 各自独立成笔，assignmentId 从配置取得（管理者可为 null）。
type ProjectTaskBinding struct {
	ActivityID         string          `json:"activityId"`
	ReporterIdentityID string          `json:"reporterIdentityId"`
	AssignmentID       *flexibleString `json:"assignmentId,omitempty"`
}

// parseMasterItemProjectBinding 从原始卡片提取活动 ID。卡片为 Aras 风格原始
// 对象：act_id 是活动 ID（兼容字符串/数字编码）。act_id 缺失时返回 false，
// 该笔按「缺少任务数据」由模型澄清，不生成可操作草案。
func parseMasterItemProjectBinding(raw json.RawMessage) (string, bool) {
	var item struct {
		ActID flexibleString `json:"act_id"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return "", false
	}
	if item.ActID == "" {
		return "", false
	}
	return string(item.ActID), true
}

// matchConfig 返回与绑定标识（活动 + 回报人同时匹配）对应的回报上下文。
// 上下文缺失表示回报身份/必要资料未取得，不能生成可操作草案。
func (d *ProjectApprovalData) matchConfig(activityID, reporterIdentityID string) *ProjectApprovalConfigEntry {
	for i := range d.ApprovalConfig {
		cfg := &d.ApprovalConfig[i]
		if string(cfg.ActivityID) == activityID && string(cfg.ReporterIdentityID) == reporterIdentityID {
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
			string(dr.ActivityID) == activityID && string(dr.ReporterIdentityID) == reporterIdentityID {
			return dr
		}
	}
	return nil
}
