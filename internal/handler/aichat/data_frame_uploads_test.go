package aichat

// 本文件测试数据框（projectTask_itemData / itemData）内平铺内联上传与请求
// 载荷落库：
//   - hoistDataFrameUploads 把数据框内带 base64 的图片/附件提升到顶层上传
//     通道（与顶层按内容去重），只保留元数据的元素不提升；
//   - 请求载荷落库包含 projectTask_itemData，且数据框内内联 base64 被剥离
//     （正文随消息附件正规落库），超限省略并置标记；
//   - approval_context 同步快照同样剥离内联 base64。

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestHoistDataFrameUploads 验证提升与去重：数据框内的内联图片/附件进入
// 顶层通道；与顶层重复的 base64 只保留一份；无 data 的元数据元素不提升。
func TestHoistDataFrameUploads(t *testing.T) {
	imgTop := pngDataURI()
	imgTask := "data:image/jpeg;base64,Sm9CxhYg=="
	attTaskData := "QVRULTFCYXNlNjQ="
	req := &AIChatRequest{
		Images: []AIImageAttachment{{Data: imgTop}},
		ProjectTaskItemData: json.RawMessage(`{
			"masterItem": [{"act_id": "A1"}],
			"images": [
				{"data": ` + quoteJSON(imgTop) + `},
				{"data": ` + quoteJSON(imgTask) + `},
				{"url": "resource://meta-only.png", "caption": "只有元数据"}
			],
			"attachments": [
				{"data": "` + attTaskData + `", "file_name": "task-spec.txt", "file_size": 10},
				{"file_name": "meta-only.pdf", "file_size": 1}
			]
		}`),
		ItemData: json.RawMessage(`{
			"attachments": [{"data": "` + attTaskData + `", "file_name": "dup.txt"}]
		}`),
	}
	hoistDataFrameUploads(req)

	if len(req.Images) != 2 {
		t.Fatalf("images = %d, want 2（顶层 + 数据框内新图；重复与元数据项跳过）", len(req.Images))
	}
	if req.Images[0].Data != imgTop || req.Images[1].Data != imgTask {
		t.Fatalf("images 顺序/内容不对: %+v", req.Images)
	}
	if len(req.Attachments) != 1 {
		t.Fatalf("attachments = %d, want 1（itemData 与 projectTask_itemData 的同内容附件去重）", len(req.Attachments))
	}
	if req.Attachments[0].FileName != "task-spec.txt" || req.Attachments[0].Data != attTaskData {
		t.Fatalf("attachments[0] = %+v", req.Attachments[0])
	}
}

// TestHoistDataFrameUploadsNoop 验证无数据框/无内联正文时不产生变化。
func TestHoistDataFrameUploadsNoop(t *testing.T) {
	req := &AIChatRequest{
		ItemData:            json.RawMessage(`{"masterItem": [], "attachments": [{"file_name": "meta.pdf"}]}`),
		ProjectTaskItemData: json.RawMessage(`null`),
	}
	hoistDataFrameUploads(req)
	if len(req.Images) != 0 || len(req.Attachments) != 0 {
		t.Fatalf("元数据-only 的数据框不应产生上传: images=%d attachments=%d", len(req.Images), len(req.Attachments))
	}
}

// TestMarshalAIChatRequestPayloadProjectTaskItemData 验证请求载荷包含
// projectTask_itemData（结构完整），且数据框内内联 base64 被剥离。
func TestMarshalAIChatRequestPayloadProjectTaskItemData(t *testing.T) {
	req := &AIChatRequest{
		Type: AIRequestTypeMessage,
		ItemData: json.RawMessage(`{
			"masterItem": [{"act_id": "A2"}],
			"images": [{"data": "` + pngDataURI() + `", "caption": "截图"}]
		}`),
		ProjectTaskItemData: json.RawMessage(`{
			"masterItem": [{"act_id": "A1"}],
			"attachments": [{"data": "QVRULTFCYXNlNjQ=", "file_name": "spec.pdf", "file_size": 10}],
			"additionalItems": [{"id": "INT-1"}]
		}`),
	}
	b := marshalAIChatRequestPayload(req)
	if b == nil {
		t.Fatal("request payload should marshal")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	pt, ok := raw["projectTask_itemData"]
	if !ok {
		t.Fatalf("projectTask_itemData 必须落库: %s", b)
	}
	s := string(pt)
	if !strings.Contains(s, "A1") || !strings.Contains(s, "spec.pdf") || !strings.Contains(s, "INT-1") {
		t.Fatalf("projectTask_itemData 结构不完整: %s", s)
	}
	if strings.Contains(s, "QVRULTFCYXNlNjQ=") {
		t.Fatalf("projectTask_itemData 不得携带 base64 正文: %s", s)
	}
	// itemData 同样脱敏：图片 data 剥离、caption 保留。
	id := string(raw["itemData"])
	if !strings.Contains(id, "A2") || !strings.Contains(id, "截图") {
		t.Fatalf("itemData 结构不完整: %s", id)
	}
	if strings.Contains(id, "iVBORw0KGgo") {
		t.Fatalf("itemData 不得携带 base64 正文: %s", id)
	}
	for _, key := range []string{"itemDataOmitted", "projectTask_itemDataOmitted"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("未超限时不应置省略标记 %s: %s", key, b)
		}
	}
}

// TestMarshalAIChatRequestPayloadProjectTaskOversize 验证脱敏后仍超限时
// projectTask_itemData 省略并置标记，其余载荷不受影响。
func TestMarshalAIChatRequestPayloadProjectTaskOversize(t *testing.T) {
	huge := strings.Repeat("a", aiChatRequestItemDataLimit)
	req := &AIChatRequest{
		Type: AIRequestTypeMessage,
		ProjectTaskItemData: json.RawMessage(
			`{"masterItem": [{"act_id": "A1"}], "note": "` + huge + `"}`),
	}
	b := marshalAIChatRequestPayload(req)
	var p AIChatRequestPayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(p.ProjectTaskItemData) != 0 || !p.ProjectTaskItemDataOmitted {
		t.Fatalf("超限 projectTask_itemData 必须省略并置标记: omitted=%d/%v", len(p.ProjectTaskItemData), p.ProjectTaskItemDataOmitted)
	}
	if p.Direction != "request" {
		t.Fatalf("其余载荷必须保留: %+v", p)
	}
}

// TestMergeApprovalContextSanitizesInlineData 验证同步快照落库前剥离数据框
// 内联 base64，结构与元数据保留；空数组清空语义不受影响。
func TestMergeApprovalContextSanitizesInlineData(t *testing.T) {
	req := &AIChatRequest{
		ItemData: json.RawMessage(`{
			"masterItem": [{"act_id": "A1"}],
			"attachments": [{"data": "QVRULTFCYXNlNjQ=", "file_name": "spec.pdf"}],
			"images": []
		}`),
	}
	merged := mergeApprovalContext(nil, req)
	if strings.Contains(string(merged.ItemData), "QVRULTFCYXNlNjQ=") {
		t.Fatalf("快照不得携带 base64: %s", merged.ItemData)
	}
	if !strings.Contains(string(merged.ItemData), "spec.pdf") || !strings.Contains(string(merged.ItemData), "A1") {
		t.Fatalf("快照应保留结构与元数据: %s", merged.ItemData)
	}
	var obj struct {
		Attachments []map[string]json.RawMessage `json:"attachments"`
		Images      []map[string]json.RawMessage `json:"images"`
	}
	if err := json.Unmarshal(merged.ItemData, &obj); err != nil {
		t.Fatalf("decode merged: %v", err)
	}
	if len(obj.Attachments) != 1 {
		t.Fatalf("attachments 元素数 = %d, want 1", len(obj.Attachments))
	}
	if _, has := obj.Attachments[0]["data"]; has {
		t.Fatalf("data 键应被剥离: %v", obj.Attachments[0])
	}
	if len(obj.Images) != 0 {
		t.Fatalf("空数组清空语义应保留: %v", obj.Images)
	}
}

// quoteJSON 把字符串编码为 JSON 字符串字面量（测试辅助）。
func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
