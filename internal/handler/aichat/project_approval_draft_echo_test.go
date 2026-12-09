package aichat

// 本文件测试项目回报草案的回显规则：模型输出 drafts 为空（纯正文/重复提示）
// 或只覆盖部分任务时，本轮已有的 editing 草案仍要随事件返回，不能是空数组；
// 没有 editing 草案的纯咨询轮次才保持空数组。

import "testing"

const projectApprovalEchoDraftData = `{
	"masterItem": [{"act_id": "A1"}],
	"approvalConfig": [{
		"activityId": "A1",
		"reporterIdentityId": "R1",
		"currentForm": {
			"operation": "report",
			"actualStart": "2026-12-01",
			"percentComplete": 0,
			"checkedTaskIds": [],
			"tasks": [],
			"records": [{"id": "", "action": "add", "properties": {"notes": "基线记录"}}],
			"deliverables": [{"id": "REL1", "relatedId": "ITM1", "action": ""}],
			"comments": []
		}
	}],
	"approvalItem": [],
	"approvalDrafts": [{
		"draftId": "D1",
		"revision": 2,
		"activityId": "A1",
		"reporterIdentityId": "R1",
		"status": "editing",
		"form": {
			"operation": "report",
			"actualStart": "2026-12-01",
			"percentComplete": 0,
			"checkedTaskIds": [],
			"tasks": [],
			"records": [{"id": "", "action": "add", "properties": {"notes": "前端最新编辑"}}],
			"deliverables": [{"id": "REL1", "relatedId": "ITM1", "action": ""}],
			"comments": []
		}
	}]
}`

// TestAssembleProjectApprovalDraftsEchoesEditingDraftOnEmptyOutput 复现
// 「重复产出时模型只回正文、drafts 为空」：草案必须原样回显，不能返回 []。
func TestAssembleProjectApprovalDraftsEchoesEditingDraftOnEmptyOutput(t *testing.T) {
	tasks := buildProjectTaskSet(mustProjectData(t, projectApprovalEchoDraftData))
	drafts := assembleProjectApprovalDrafts(nil, tasks, nil, nil)

	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1（回显已有 editing 草案）", len(drafts))
	}
	got := drafts[0]
	if got.DraftID != "D1" || got.Revision != 2 || got.Status != ProjectApprovalStatusEditing {
		t.Fatalf("echoed draft = %s rev %d status %s, want D1 rev 2 editing",
			got.DraftID, got.Revision, got.Status)
	}
	if got.Form == nil ||
		len(got.Form.Records) != 1 ||
		len(got.Form.Deliverables) != 1 {
		t.Fatalf("echoed form lost baseline content: %+v", got.Form)
	}
	if got.Form.Records[0].Properties["notes"] != "前端最新编辑" {
		t.Fatalf("echoed form should keep frontend editing baseline: %+v", got.Form.Records[0])
	}
}

// TestAssembleProjectApprovalDraftsEchoesUncoveredDraft 验证模型只改写其中
// 一笔时，其余未被提及的 editing 草案也要回显。
func TestAssembleProjectApprovalDraftsEchoesUncoveredDraft(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}, {"act_id": "A2"}],
		"approvalConfig": [
			{"activityId": "A1", "reporterIdentityId": "R1"},
			{"activityId": "A2", "reporterIdentityId": "R2"}
		],
		"approvalItem": [],
		"approvalDrafts": [{
			"draftId": "D2",
			"revision": 3,
			"activityId": "A2",
			"reporterIdentityId": "R2",
			"status": "editing",
			"form": {
				"operation": "report",
				"actualStart": "2026-12-01",
				"percentComplete": 0,
				"checkedTaskIds": [],
				"tasks": [],
				"records": [],
				"deliverables": [],
				"comments": []
			}
		}]
	}`)
	modelDrafts := []projectApprovalModelDraft{{
		ActivityID:         "A1",
		ReporterIdentityID: "R1",
		Form:               &projectApprovalModelForm{},
	}}

	drafts := assembleProjectApprovalDrafts(modelDrafts, buildProjectTaskSet(data), nil, nil)
	if len(drafts) != 2 {
		t.Fatalf("drafts = %d, want 2（模型草案 + 未改写草案回显）", len(drafts))
	}
	byKey := map[string]*ProjectApprovalDraft{}
	for _, d := range drafts {
		byKey[string(d.ActivityID)+"/"+string(d.ReporterIdentityID)] = d
	}
	if d := byKey["A1/R1"]; d == nil || d.DraftID == "" || d.Revision != 1 {
		t.Fatalf("model draft A1/R1 = %+v, want new draft rev 1", d)
	}
	if d := byKey["A2/R2"]; d == nil || d.DraftID != "D2" || d.Revision != 3 {
		t.Fatalf("echoed draft A2/R2 = %+v, want D2 rev 3", d)
	}
}

// TestAssembleProjectApprovalDraftsEmptyWithoutEditingDraft 验证没有 editing
// 草案时，纯正文回答仍返回空数组（不发无意义的草案卡）。
func TestAssembleProjectApprovalDraftsEmptyWithoutEditingDraft(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1"}],
		"approvalItem": [],
		"approvalDrafts": []
	}`)
	if got := assembleProjectApprovalDrafts(nil, buildProjectTaskSet(data), nil, nil); len(got) != 0 {
		t.Fatalf("drafts = %+v, want empty without editing draft", got)
	}
}

// TestEchoProjectApprovalInputDraftFallsBackToCurrentForm 验证 editing 草案
// 没有 form 时回退 currentForm，且缺失 draftId 时补一个，避免前端拿到空 ID。
func TestEchoProjectApprovalInputDraftFallsBackToCurrentForm(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{
			"activityId": "A1",
			"reporterIdentityId": "R1",
			"currentForm": {
				"operation": "report",
				"actualStart": "2026-12-01",
				"percentComplete": 0,
				"checkedTaskIds": [],
				"tasks": [],
				"records": [],
				"deliverables": [],
				"comments": []
			}
		}],
		"approvalItem": [],
		"approvalDrafts": [{
			"draftId": "",
			"revision": 0,
			"activityId": "A1",
			"reporterIdentityId": "R1",
			"status": "editing",
			"form": null
		}]
	}`)
	tasks := buildProjectTaskSet(data)
	if len(tasks.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(tasks.tasks))
	}
	d := echoProjectApprovalInputDraft(tasks.tasks[0])
	if d == nil || d.Form == nil {
		t.Fatalf("echoed draft/form = %+v, want currentForm fallback", d)
	}
	if d.DraftID == "" || d.Revision != 1 || d.Status != ProjectApprovalStatusEditing {
		t.Fatalf("fallback identity = %s rev %d status %s, want generated ID rev 1 editing",
			d.DraftID, d.Revision, d.Status)
	}
}
