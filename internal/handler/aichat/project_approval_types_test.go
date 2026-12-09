package aichat

// 项目任务汇报/筛选流程的单元测试：绑定与任务集合构建（活动+回报人成笔）、
// 未提及区块保留/已提及转化的合并语义、草案结构硬校验、版本组装与任务
// 筛选绑定校验。

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustProjectForm(t *testing.T, raw string) *ProjectApprovalForm {
	t.Helper()
	var f ProjectApprovalForm
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("unmarshal form: %v", err)
	}
	return f.normalize()
}

func mustProjectData(t *testing.T, raw string) *ProjectApprovalData {
	t.Helper()
	d, err := parseProjectApprovalData(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("parse data: %v", err)
	}
	return d
}

// TestBuildProjectTaskSet 验证：已添加活动才成笔；同一活动多回报人独立成笔；
// 未添加活动与缺失回报身份的配置被跳过；同一活动+回报人只保留一份。
func TestBuildProjectTaskSet(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}, {"act_id": "A2"}, {"name": "缺act_id"}],
		"approvalConfig": [
			{"activityId": "A1", "reporterIdentityId": "R1", "assignmentId": "ASG1"},
			{"activityId": "A1", "reporterIdentityId": "R2", "assignmentId": null},
			{"activityId": "A1", "reporterIdentityId": "R1", "assignmentId": "ASG1"},
			{"activityId": "A9", "reporterIdentityId": "R1"},
			{"activityId": "A2", "reporterIdentityId": ""}
		],
		"approvalItem": [],
		"approvalDrafts": []
	}`)
	set := buildProjectTaskSet(data)
	if len(set.tasks) != 2 {
		t.Fatalf("tasks = %d, want 2 (A1/R1, A1/R2)", len(set.tasks))
	}
	r1 := set.lookup("A1", "R1")
	if r1 == nil || r1.binding.AssignmentID == nil || *r1.binding.AssignmentID != "ASG1" {
		t.Fatalf("A1/R1 binding = %+v, want assignmentId ASG1", r1)
	}
	r2 := set.lookup("A1", "R2")
	if r2 == nil || r2.binding.AssignmentID != nil {
		t.Fatalf("A1/R2 binding = %+v, want assignmentId nil（管理者）", r2)
	}
	if set.lookup("A2", "R1") != nil || set.lookup("A9", "R1") != nil {
		t.Fatalf("未添加/缺身份的配置不应成笔")
	}
	if set.empty() {
		t.Fatalf("set should not be empty")
	}
}

// TestMergeProjectApprovalFormPreserveWhenOmitted 验证合并语义：未提及区块
// 保留基线；deliverables 始终保留基线；operation 沿用输入值。
func TestMergeProjectApprovalFormPreserveWhenOmitted(t *testing.T) {
	baseline := mustProjectForm(t, `{
		"operation": "complete",
		"actualStart": "2026-11-10",
		"percentComplete": 40,
		"checkedTaskIds": ["T1"],
		"tasks": [{"id": "T1", "label": "任务一", "percentComplete": 40, "dueDate": "2026-11-20", "properties": {"comments": ""}}],
		"records": [{"id": "REC1", "clientId": "c1", "ownerIdentityId": "R1", "action": "update", "dateFrom": "2026-11-10", "dateTo": "2026-11-14", "hours": 24}],
		"deliverables": [{"id": "REL1", "relatedId": "ITM1"}],
		"comments": [{"id": "C1", "clientId": "cc1", "ownerIdentityId": "R1", "action": "update", "date": "2026-11-12", "text": "说明"}]
	}`)
	// 只明确输出 percentComplete，其余区块全部省略。
	pc := flexibleInt(60)
	out := mergeProjectApprovalForm(&projectApprovalModelForm{PercentComplete: &pc}, baseline)
	if out.Operation != "complete" {
		t.Fatalf("operation = %q, want 沿用输入值 complete", out.Operation)
	}
	if out.ActualStart != "2026-11-10" || out.PercentComplete == nil || *out.PercentComplete != 60 {
		t.Fatalf("scalar merge wrong: actualStart=%q percent=%v", out.ActualStart, out.PercentComplete)
	}
	if len(out.CheckedTaskIDs) != 1 || out.CheckedTaskIDs[0] != "T1" {
		t.Fatalf("checkedTaskIds = %v, want 保留基线 [T1]", out.CheckedTaskIDs)
	}
	if len(out.Tasks) != 1 || len(out.Records) != 1 || len(out.Comments) != 1 {
		t.Fatalf("未提及区块应保留基线：tasks=%d records=%d comments=%d", len(out.Tasks), len(out.Records), len(out.Comments))
	}
	if string(out.Deliverables[0]) != `{"id": "REL1", "relatedId": "ITM1"}` {
		t.Fatalf("deliverables 应原样保留基线，got %s", out.Deliverables[0])
	}
}

// TestMergeProjectApprovalFormApplyWhenMentioned 验证：明确输出的区块整体采用
// （转化），包括有效 0 与显式空勾选。
func TestMergeProjectApprovalFormApplyWhenMentioned(t *testing.T) {
	baseline := mustProjectForm(t, `{
		"percentComplete": 40,
		"checkedTaskIds": ["T1"],
		"tasks": [{"id": "T1", "label": "任务一", "percentComplete": 40}]
	}`)
	zero := flexibleInt(0)
	out := mergeProjectApprovalForm(&projectApprovalModelForm{
		PercentComplete: &zero,
		CheckedTaskIDs:  []string{},
		Tasks:           []ProjectTaskRow{{ID: "T1", Label: "任务一（改）", PercentComplete: &zero}},
	}, baseline)
	if out.PercentComplete == nil || *out.PercentComplete != 0 {
		t.Fatalf("percentComplete = %v, want 有效 0", out.PercentComplete)
	}
	if len(out.CheckedTaskIDs) != 0 {
		t.Fatalf("checkedTaskIds = %v, want 显式清空 []", out.CheckedTaskIDs)
	}
	if out.Tasks[0].Label != "任务一（改）" {
		t.Fatalf("tasks 未按已提及区块转化：%+v", out.Tasks[0])
	}
}

// TestMergeProjectApprovalFormEmptyBaseline 验证：无基线时也能生成完整表单
// （空切片而非 null）。
func TestMergeProjectApprovalFormEmptyBaseline(t *testing.T) {
	out := mergeProjectApprovalForm(nil, nil)
	b, _ := json.Marshal(out)
	s := string(b)
	for _, key := range []string{`"tasks":[]`, `"records":[]`, `"deliverables":[]`, `"comments":[]`, `"checkedTaskIds":[]`} {
		if !strings.Contains(s, key) {
			t.Fatalf("form 缺少空集合字段 %s：%s", key, s)
		}
	}
	if out.Operation != "report" || out.ActualStart != "" {
		t.Fatalf("默认基线 = report/空，got %q/%q", out.Operation, out.ActualStart)
	}
}

// TestValidateProjectApprovalDrafts 验证结构卡控：未知绑定、任务定义增删、
// 清空区块、未知关系 ID、新增行缺 clientId、完成度越界、日期格式。
func TestValidateProjectApprovalDrafts(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{
			"activityId": "A1", "reporterIdentityId": "R1",
			"tasks": [{"id": "T1"}, {"id": "T2"}],
			"currentForm": {
				"records": [{"id": "REC1", "clientId": "c1", "ownerIdentityId": "R1"}],
				"comments": [{"id": "C1", "clientId": "cc1", "ownerIdentityId": "R1"}]
			}
		}],
		"approvalItem": [],
		"approvalDrafts": []
	}`)
	tasks := buildProjectTaskSet(data)
	if tasks.empty() {
		t.Fatalf("task set should have A1/R1")
	}
	pc := flexibleInt(150)
	bad := []projectApprovalModelDraft{
		{ActivityID: "A1", ReporterIdentityID: "R9", Form: &projectApprovalModelForm{}},                     // 未知绑定
		{ActivityID: "A1", ReporterIdentityID: "R1", Form: &projectApprovalModelForm{PercentComplete: &pc}}, // 完成度越界
	}
	problems := validateProjectApprovalDrafts(bad, tasks)
	if len(problems) != 2 {
		t.Fatalf("problems = %v, want 2", problems)
	}
	// 任务定义增删 + 勾选未知 ID + 清空记录
	form := &projectApprovalModelForm{
		CheckedTaskIDs: []string{"T9"},
		Tasks:          []ProjectTaskRow{{ID: "T1", Label: "只留一个"}},
		Records:        []ProjectRecordRow{},
		Comments:       []ProjectCommentRow{{ID: "C9", ClientID: "cc9", OwnerIdentityID: "R1"}},
	}
	problems = validateProjectApprovalDrafts([]projectApprovalModelDraft{
		{ActivityID: "A1", ReporterIdentityID: "R1", Form: form},
	}, tasks)
	want := []string{"checkedTaskIds", "tasks", "records", "comments"}
	for _, w := range want {
		found := false
		for _, p := range problems {
			if strings.Contains(p, w) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("problems = %v, 缺少包含 %q 的违约项", problems, w)
		}
	}
}

// TestValidateProjectRecordRows 验证记录行的行身份与必填规则。
func TestValidateProjectRecordRows(t *testing.T) {
	base := mustProjectForm(t, `{"records": [{"id": "REC1", "clientId": "c1", "ownerIdentityId": "R1", "dateFrom": "2026-11-10", "dateTo": "2026-11-14", "hours": 24}]}`)
	problems := validateProjectRecordRows([]ProjectRecordRow{
		{ID: "REC9", ClientID: "c9"}, // 未知关系
		{ID: "", Action: "add", OwnerIdentityID: "R1", DateFrom: "2026-11-18", DateTo: "2026-11-19", Hours: 8},                 // 缺 clientId
		{ID: "", ClientID: "c2", Action: "add", OwnerIdentityID: "R1", DateFrom: "2026-11-18", DateTo: "2026-11-17", Hours: 8}, // 结束早于开始
	}, baselineRecordIDs(base), "form")
	if len(problems) != 3 {
		t.Fatalf("problems = %v, want 3", problems)
	}
}

// TestAssembleProjectApprovalDraft 验证：沿用输入草案递增 revision，新实例
// revision 为 1；表单为合并结果。
func TestAssembleProjectApprovalDraft(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1", "currentForm": {"percentComplete": 20}}],
		"approvalItem": [],
		"approvalDrafts": [{"draftId": "D1", "revision": 2, "activityId": "A1", "reporterIdentityId": "R1", "status": "editing", "form": {"percentComplete": 30}}]
	}`)
	tasks := buildProjectTaskSet(data)
	d := assembleProjectApprovalDraft(projectApprovalModelDraft{
		ActivityID: "A1", ReporterIdentityID: "R1", Form: &projectApprovalModelForm{},
	}, tasks.lookup("A1", "R1"), nil)
	if d.DraftID != "D1" || d.Revision != 3 {
		t.Fatalf("draft = %s rev %d, want D1 rev 3", d.DraftID, d.Revision)
	}
	if d.Form == nil || d.Form.PercentComplete == nil || *d.Form.PercentComplete != 30 {
		t.Fatalf("form 应保留 editing 草案基线，got %+v", d.Form)
	}
	if d.Status != ProjectApprovalStatusEditing {
		t.Fatalf("status = %s, want editing", d.Status)
	}
	// 新实例
	nd := assembleProjectApprovalDraft(projectApprovalModelDraft{
		ActivityID: "A1", ReporterIdentityID: "R1", Form: &projectApprovalModelForm{},
	}, &projectTaskContext{binding: ProjectTaskBinding{ActivityID: "A1", ReporterIdentityID: "R1"}}, nil)
	if nd.Revision != 1 || nd.DraftID == "" || nd.DraftID == "D1" {
		t.Fatalf("new draft = %s rev %d, want 新 ID rev 1", nd.DraftID, nd.Revision)
	}
}

// TestSelectProjectTasks 验证任务筛选绑定的成员校验与去重。
func TestSelectProjectTasks(t *testing.T) {
	entries := []projectTaskIndexEntry{{activityID: "A1"}, {activityID: "A2"}}
	selected, problems := selectProjectTasks([]ProjectTaskRef{
		{ActivityID: "A1"}, {ActivityID: "A1"}, {ActivityID: "A9"}, {ActivityID: " "},
	}, entries)
	if len(selected) != 1 || selected[0].ActivityID != "A1" {
		t.Fatalf("selected = %+v, want [A1]", selected)
	}
	if len(problems) != 2 {
		t.Fatalf("problems = %v, want 2（A9 不在索引、缺 activityId）", problems)
	}
}

// TestParseProjectTaskIndex 验证索引解析与脏数据跳过。
func TestParseProjectTaskIndex(t *testing.T) {
	entries, err := parseProjectTaskIndex(json.RawMessage(`[
		{"activityId": "A1", "name": "任务一"},
		{"name": "缺活动ID"},
		{"activityId": "A2"}
	]`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(entries) != 2 || entries[0].activityID != "A1" || entries[1].activityID != "A2" {
		t.Fatalf("entries = %+v", entries)
	}
	if _, err := parseProjectTaskIndex(json.RawMessage(`{"activityId": "A1"}`)); err == nil {
		t.Fatalf("非数组应报错")
	}
}

// TestFlexibleParsingRealShapes 验证真实前端编码的容错解析：配置任务 id 为
// Aras 对象引用、完成度/工时为字符串数字、说明行携带 properties。
func TestFlexibleParsingRealShapes(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{
			"activityId": "A1",
			"reporterIdentityId": "R1",
			"assignmentId": null,
			"tasks": [
				{"id": {"#text": "T1", "@aras.type": "Activity2 Task", "@aras.keyed_name": "T1"}, "is_required": "1"},
				{"id": "T2"}
			],
			"currentForm": {
				"operation": "report",
				"actualStart": "2024-05-25",
				"percentComplete": "80",
				"checkedTaskIds": ["T1"],
				"tasks": [{"id": {"#text": "T1"}, "label": "任务", "percentComplete": "60", "dueDate": "2025-12-12", "properties": {"comments": null}}],
				"records": [{"id": "REC1", "clientId": "REC1", "ownerIdentityId": "R1", "dateFrom": "2025-03-02", "dateTo": "2025-10-19", "hours": "34", "properties": {"notes": "x"}}],
				"deliverables": [],
				"comments": [{"id": "C1", "clientId": "C1", "ownerIdentityId": "R1", "date": "2025-11-14", "text": "y", "properties": {}}]
			}
		}],
		"approvalItem": [],
		"approvalDrafts": []
	}`)
	tasks := buildProjectTaskSet(data)
	if tasks.empty() {
		t.Fatalf("task set should have A1/R1")
	}
	task := tasks.lookup("A1", "R1")
	if task == nil || task.cfg == nil {
		t.Fatalf("A1/R1 context missing")
	}
	if len(task.cfg.Tasks) != 2 || string(task.cfg.Tasks[0].ID) != "T1" || string(task.cfg.Tasks[1].ID) != "T2" {
		t.Fatalf("config task ids = %+v, want T1（对象引用）/T2（字符串）", task.cfg.Tasks)
	}
	form := task.cfg.CurrentForm
	if form == nil {
		t.Fatalf("currentForm missing")
	}
	if form.PercentComplete == nil || *form.PercentComplete != 80 {
		t.Fatalf("percentComplete = %v, want 80（字符串数字容错）", form.PercentComplete)
	}
	if len(form.Tasks) != 1 || string(form.Tasks[0].ID) != "T1" || form.Tasks[0].PercentComplete == nil || *form.Tasks[0].PercentComplete != 60 {
		t.Fatalf("form tasks = %+v, want T1/60（对象引用与字符串数字容错）", form.Tasks)
	}
	if len(form.Records) != 1 || form.Records[0].Hours != 34 {
		t.Fatalf("records hours = %+v, want 34（字符串数字容错）", form.Records)
	}
	if len(form.Comments) != 1 || len(form.Comments[0].Properties) != 0 {
		t.Fatalf("comments = %+v, want 1 行且 properties 保留", form.Comments)
	}
}

// TestRowSerializationPreservesEmpties 验证序列化保真：action/previousAction
// 空字符串、properties 空对象在输出中保留，不因 omitempty 被丢弃。
func TestRowSerializationPreservesEmpties(t *testing.T) {
	base := mustProjectForm(t, `{
		"operation": "report",
		"actualStart": "",
		"percentComplete": null,
		"checkedTaskIds": [],
		"tasks": [{"id": "T1", "label": "", "percentComplete": null, "dueDate": "", "properties": {"comments": null}, "action": ""}],
		"records": [{"id": "R1", "clientId": "c1", "ownerIdentityId": "O1", "action": "", "previousAction": "", "dateFrom": "", "dateTo": "", "hours": 0, "properties": {}}],
		"deliverables": [],
		"comments": [{"id": "C1", "clientId": "c2", "ownerIdentityId": "O1", "action": "delete", "previousAction": "", "date": "2025-11-14", "text": "x", "properties": {}}]
	}`)
	out := mergeProjectApprovalForm(&projectApprovalModelForm{}, base)
	b, _ := json.Marshal(out)
	s := string(b)
	for _, want := range []string{`"action":""`, `"previousAction":""`, `"properties":{}`} {
		if !strings.Contains(s, want) {
			t.Fatalf("序列化缺少 %s：%s", want, s)
		}
	}
	if strings.Contains(s, `"properties": null`) {
		t.Fatalf("properties 不应输出 null：%s", s)
	}
	// 未改动行通过合并后应完整保留 action 原值与 properties 空对象。
	var roundtrip ProjectApprovalForm
	if err := json.Unmarshal(b, &roundtrip); err != nil {
		t.Fatalf("roundtrip unmarshal: %v", err)
	}
	if len(roundtrip.Comments) != 1 || roundtrip.Comments[0].Action != "delete" || roundtrip.Comments[0].PreviousAction != "" {
		t.Fatalf("comments roundtrip = %+v, want delete + previousAction 空串保留", roundtrip.Comments)
	}
	if roundtrip.Comments[0].Properties == nil {
		t.Fatalf("comments properties 应保留空对象而非 nil")
	}
}

// TestRepairDeletedPreviousAction 验证删除行 previousAction 兜底：模型漏传时
// 按输入基线补回删除前状态（""、update，基线已待删除行恢复原 previousAction）。
func TestRepairDeletedPreviousAction(t *testing.T) {
	base := mustProjectForm(t, `{
		"operation": "report",
		"actualStart": "",
		"percentComplete": null,
		"checkedTaskIds": [],
		"tasks": [],
		"records": [
			{"id": "R1", "clientId": "c1", "ownerIdentityId": "O1", "action": "", "dateFrom": "2025-03-02", "dateTo": "2025-10-19", "hours": 34, "properties": {}},
			{"id": "R2", "clientId": "c2", "ownerIdentityId": "O1", "action": "update", "dateFrom": "2025-03-02", "dateTo": "2025-10-19", "hours": 34, "properties": {}},
			{"id": "R3", "clientId": "c3", "ownerIdentityId": "O1", "action": "delete", "previousAction": "update", "dateFrom": "2025-03-02", "dateTo": "2025-10-19", "hours": 34, "properties": {}}
		],
		"deliverables": [],
		"comments": [
			{"id": "C1", "clientId": "c4", "ownerIdentityId": "O1", "action": "update", "date": "2025-11-14", "text": "x", "properties": {}}
		]
	}`)
	// 模型输出删除行，故意不写 previousAction（旧行为），后端应兜底补齐。
	model := &projectApprovalModelForm{
		Records: []ProjectRecordRow{
			{ID: "R1", ClientID: "c1", OwnerIdentityID: "O1", Action: "delete", DateFrom: "2025-03-02", DateTo: "2025-10-19", Hours: 34},
			{ID: "R2", ClientID: "c2", OwnerIdentityID: "O1", Action: "delete", DateFrom: "2025-03-02", DateTo: "2025-10-19", Hours: 34},
			{ID: "R3", ClientID: "c3", OwnerIdentityID: "O1", Action: "delete", DateFrom: "2025-03-02", DateTo: "2025-10-19", Hours: 34},
		},
		Comments: []ProjectCommentRow{
			{ID: "C1", ClientID: "c4", OwnerIdentityID: "O1", Action: "delete", Date: "2025-11-14", Text: "x"},
		},
	}
	out := mergeProjectApprovalForm(model, base)
	want := map[string]string{"R1": "", "R2": "update", "R3": "update"}
	for _, r := range out.Records {
		if r.PreviousAction != want[string(r.ID)] {
			t.Fatalf("record %s previousAction = %q, want %q", r.ID, r.PreviousAction, want[string(r.ID)])
		}
	}
	if out.Comments[0].PreviousAction != "update" {
		t.Fatalf("comment C1 previousAction = %q, want update", out.Comments[0].PreviousAction)
	}
}

// TestBuildGeneratedDeliverables 验证产出资料转行：数组元素映射、无 id 跳过、
// 单对象兼容、singleData 当前单、raw 统一为额外资讯包装形态。
func TestBuildGeneratedDeliverables(t *testing.T) {
	items := json.RawMessage(`[
		{"id": "ITM1", "label": "需求规格说明书", "itemType": "Document", "itemTypeId": "IT_DOC", "raw_extra": 1},
		{"id": {"#text": "ITM2"}, "keyed_name": "测试文档2", "@aras.type": "Document", "@aras.typeId": "IT_DOC"},
		{"label": "没有ID的元素"}
	]`)
	single := json.RawMessage(`{"@aras.id": "ITM9", "@aras.keyed_name": "当前单文档", "@aras.type": "Document", "@aras.typeId": "IT_DOC", "extra": {"k": "v"}}`)
	rows := buildGeneratedDeliverables(items, single, "OWNER1")
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3（无 id 元素跳过）", len(rows))
	}
	checks := make([]map[string]interface{}, 0, len(rows))
	for _, raw := range rows {
		var m map[string]interface{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("row unmarshal: %v", err)
		}
		checks = append(checks, m)
	}
	r0 := checks[0]
	if r0["relatedId"] != "ITM1" || r0["name"] != "需求规格说明书" || r0["relatedType"] != "Document" || r0["relatedTypeId"] != "IT_DOC" {
		t.Fatalf("row0 = %v", r0)
	}
	if r0["action"] != "add" || r0["id"] != "" || r0["clientId"] == "" || r0["ownerIdentityId"] != "OWNER1" {
		t.Fatalf("row0 行身份 = %v, want add/空id/唯一clientId/OWNER1", r0)
	}
	raw0, ok := r0["raw"].(map[string]interface{})
	if !ok {
		t.Fatalf("row0 raw 应为包装对象，got %v", r0["raw"])
	}
	if raw0["label"] != "需求规格说明书" || raw0["itemId"] != "ITM1" ||
		raw0["itemTypeId"] != "IT_DOC" || raw0["itemTypeName"] != "Document" {
		t.Fatalf("row0 raw 包装字段错误：%v", raw0)
	}
	inner0, ok := raw0["itemData"].(map[string]interface{})
	if !ok || inner0["id"] != "ITM1" || inner0["raw_extra"] != float64(1) {
		t.Fatalf("row0 raw.itemData 应为原始记录：%v", raw0["itemData"])
	}
	if checks[1]["relatedId"] != "ITM2" {
		t.Fatalf("row1 对象引用 id 未解析：%v", checks[1])
	}
	if checks[2]["relatedId"] != "ITM9" || checks[2]["name"] != "当前单文档" {
		t.Fatalf("row2 singleData 当前单映射错误：%v", checks[2])
	}
	raw2, ok := checks[2]["raw"].(map[string]interface{})
	if !ok {
		t.Fatalf("row2 raw 应为包装对象：%v", checks[2]["raw"])
	}
	if raw2["itemId"] != "ITM9" || raw2["label"] != "当前单文档" {
		t.Fatalf("row2 raw 包装字段错误：%v", raw2)
	}
	inner2, ok := raw2["itemData"].(map[string]interface{})
	if !ok || inner2["@aras.id"] != "ITM9" {
		t.Fatalf("row2 raw.itemData 应为当前单原始记录：%v", raw2["itemData"])
	}
}

// TestAppendGeneratedDeliverables 验证生成行追加与按 relatedId 去重。
func TestAppendGeneratedDeliverables(t *testing.T) {
	base := mustProjectForm(t, `{
		"deliverables": [{"id": "REL1", "clientId": "c1", "relatedId": "ITM1", "action": ""}]
	}`)
	gen := buildGeneratedDeliverables(json.RawMessage(`[
		{"id": "ITM1", "label": "重复物件"},
		{"id": "ITM2", "label": "新物件"}
	]`), nil, "OWNER1")
	appendGeneratedDeliverables(base, gen)
	if len(base.Deliverables) != 2 {
		t.Fatalf("deliverables = %d, want 2（ITM1 与基线重复被跳过）", len(base.Deliverables))
	}
	var last map[string]interface{}
	if err := json.Unmarshal(base.Deliverables[1], &last); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if last["relatedId"] != "ITM2" {
		t.Fatalf("追加行 relatedId = %v, want ITM2", last["relatedId"])
	}
}

// TestBuildGeneratedDeliverablesWrapperShape 验证前端额外资讯包装结构
// {itemData:{...}, itemId, itemTypeId, itemTypeName, label} 的映射：
// relatedId 取 itemId、类型取 itemData 内真实类型（不能取 itemTypeName 关系名）。
func TestBuildGeneratedDeliverablesWrapperShape(t *testing.T) {
	items := json.RawMessage(`[
		{
			"itemData": {
				"@aras.id": "C429885AAD81445EBC28AD30FC369D15",
				"@aras.type": "CAD",
				"@aras.typeId": "CCF205347C814DD1AF056875E0A880AC",
				"keyed_name": "PDF",
				"name": "PDF"
			},
			"itemId": "C429885AAD81445EBC28AD30FC369D15",
			"itemTypeId": "CCF205347C814DD1AF056875E0A880AC",
			"itemTypeName": "link_ItemTags",
			"label": "PDF"
		}
	]`)
	rows := buildGeneratedDeliverables(items, nil, "OWNER1")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（包装结构必须能生成行）", len(rows))
	}
	var m map[string]interface{}
	if err := json.Unmarshal(rows[0], &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["relatedId"] != "C429885AAD81445EBC28AD30FC369D15" {
		t.Fatalf("relatedId = %v, want itemId", m["relatedId"])
	}
	if m["name"] != "PDF" {
		t.Fatalf("name = %v, want PDF", m["name"])
	}
	if m["relatedType"] != "CAD" {
		t.Fatalf("relatedType = %v, want CAD（不能取 itemTypeName=link_ItemTags）", m["relatedType"])
	}
	if m["relatedTypeId"] != "CCF205347C814DD1AF056875E0A880AC" {
		t.Fatalf("relatedTypeId = %v", m["relatedTypeId"])
	}
	if m["action"] != "add" || m["ownerIdentityId"] != "OWNER1" {
		t.Fatalf("行身份 = %v", m)
	}
	raw, ok := m["raw"].(map[string]interface{})
	if !ok {
		t.Fatalf("raw 应保留原始包装元素，got %v", m["raw"])
	}
	if _, ok := raw["itemData"]; !ok {
		t.Fatalf("raw 应包含 itemData 原始对象：%v", raw)
	}
	if raw["itemTypeName"] != "link_ItemTags" {
		t.Fatalf("已是包装的来源应原样保留（itemTypeName 不被改写）：%v", raw)
	}
}
