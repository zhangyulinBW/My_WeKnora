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
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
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

// TestFlatDeliverablesPascalCaseKeys 验证 OPLM 前端的帕斯卡命名数据框键
// （AdditionalItems/Attachments/Images）按大小写不敏感识别，且包装形状的
// additionalItems 能生成产出行（本例源自远端真实会话的失败场景）。
func TestFlatDeliverablesPascalCaseKeys(t *testing.T) {
	raw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"AdditionalItems": [
			{"itemId": "CAD-1", "itemTypeId": "IT_CAD", "itemTypeName": "link_ItemTags", "label": "sssss",
			 "itemData": {"@aras.id": "CAD-1", "@aras.type": "CAD", "@aras.typeId": "IT_CAD", "keyed_name": "sssss"}}
		],
		"Attachments": [{"data": "QVRULTFCYXNlNjQ=", "file_name": "spec.docx"}]
	}`)
	req := &AIChatRequest{}
	rd := resolveReportDeliverables(raw, req)
	if rd == nil {
		t.Fatal("帕斯卡命名键应被识别为任务自己的交付物")
	}
	if !strings.Contains(string(rd.AdditionalItems), "CAD-1") {
		t.Fatalf("AdditionalItems 未解析: %s", rd.AdditionalItems)
	}
	if strings.Contains(string(rd.Attachments), "QVRULTFCYXNlNjQ=") {
		t.Fatalf("Attachments 的 base64 应被剥离: %s", rd.Attachments)
	}
	if !strings.Contains(string(rd.Attachments), "spec.docx") {
		t.Fatalf("Attachments 元数据应保留: %s", rd.Attachments)
	}
	rows := buildGeneratedDeliverables(rd.AdditionalItems, nil, "OWNER1")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（包装形状 CAD 物件应生成交付物行）", len(rows))
	}
	var row map[string]interface{}
	if err := json.Unmarshal(rows[0], &row); err != nil {
		t.Fatalf("unmarshal row: %v", err)
	}
	if row["relatedId"] != "CAD-1" || row["name"] != "sssss" || row["relatedType"] != "CAD" {
		t.Fatalf("row = %v", row)
	}
}

// TestSanitizeDataFrameForPayloadPascalCase 验证脱敏对大写键生效，且键被
// 改写为规范小写（快照/载荷不再携带 base64）。
func TestSanitizeDataFrameForPayloadPascalCase(t *testing.T) {
	raw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"Attachments": [{"data": "QVRULTFCYXNlNjQ=", "file_name": "spec.docx"}],
		"Images": [{"data": "data:image/png;base64,AAAA", "caption": "截图"}]
	}`)
	out := sanitizeDataFrameForPayload(raw)
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := obj["Attachments"]; ok {
		t.Fatalf("大写键应改写为规范小写: %s", out)
	}
	s := string(out)
	if strings.Contains(s, "QVRULTFCYXNlNjQ=") || strings.Contains(s, "data:image/png") {
		t.Fatalf("base64 应被剥离: %s", s)
	}
	if !strings.Contains(string(obj["attachments"]), "spec.docx") || !strings.Contains(string(obj["images"]), "截图") {
		t.Fatalf("元数据应保留: %s", s)
	}
}

// TestWithFlatReportDeliverablesReplacesPascalCase 验证注入时删除大小写
// 变体，输出只保留规范小写键，不产生重复字段。
func TestWithFlatReportDeliverablesReplacesPascalCase(t *testing.T) {
	raw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"AdditionalItems": [{"id": "OLD"}],
		"Attachments": [{"data": "QVRULTFCYXNlNjQ=", "file_name": "old.docx"}]
	}`)
	rd := &projectReportDeliverables{
		AdditionalItems: json.RawMessage(`[{"id": "NEW"}]`),
		Attachments:     json.RawMessage(`[{"file_name": "new.docx"}]`),
	}
	out, err := withFlatReportDeliverables(raw, rd)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, banned := range []string{"AdditionalItems", "Attachments", "Images"} {
		if _, ok := obj[banned]; ok {
			t.Fatalf("大小写变体键 %s 应被删除: %s", banned, out)
		}
	}
	if !strings.Contains(string(obj["additionalItems"]), "NEW") || strings.Contains(string(obj["additionalItems"]), "OLD") {
		t.Fatalf("additionalItems 应为规范小写键的新值: %s", out)
	}
	if !strings.Contains(string(obj["attachments"]), "new.docx") {
		t.Fatalf("attachments 应为规范小写键: %s", out)
	}
}

// TestHoistDataFrameUploadsPascalCase 验证提升逻辑对帕斯卡命名键生效。
func TestHoistDataFrameUploadsPascalCase(t *testing.T) {
	req := &AIChatRequest{
		ProjectTaskItemData: json.RawMessage(`{
			"Attachments": [{"data": "QVRULTFCYXNlNjQ=", "file_name": "spec.docx"}],
			"Images": [{"data": "` + pngDataURI() + `"}]
		}`),
	}
	hoistDataFrameUploads(req)
	if len(req.Images) != 1 {
		t.Fatalf("images = %d, want 1", len(req.Images))
	}
	if len(req.Attachments) != 1 || req.Attachments[0].FileName != "spec.docx" {
		t.Fatalf("attachments = %+v", req.Attachments)
	}
}

// TestBuildDeliverableFileContents 验证交付物附件提取内容的内联规则：
// 正常内容保留、超长截断并注明、空内容注明缺失、合计上限生效。
func TestBuildDeliverableFileContents(t *testing.T) {
	atts := types.MessageAttachments{
		{FileName: "a.txt", FileType: ".txt", Content: "逐行内容", LineCount: 1},
		{FileName: "empty.pdf", FileType: ".pdf"},
		{FileName: "big.xlsx", FileType: ".xlsx", Content: strings.Repeat("行内容", 3000)},
	}
	files := buildDeliverableFileContents(atts)
	if len(files) != 3 {
		t.Fatalf("files = %d, want 3", len(files))
	}
	if files[0].Content != "逐行内容" || files[0].ContentNote != "" {
		t.Fatalf("files[0] = %+v", files[0])
	}
	if files[1].Content != "" || files[1].ContentNote == "" {
		t.Fatalf("files[1] = %+v（空内容应注明）", files[1])
	}
	if utf8.RuneCountInString(files[2].Content) != deliverableFileContentMaxRunes || files[2].ContentNote == "" {
		t.Fatalf("files[2] 应截断并注明: %+v", files[2])
	}

	// 合计上限：前 5 个文件各 6000 字刚好用满 30000，第 6 个文件应整体省略。
	atts = make(types.MessageAttachments, 0, 6)
	for i := 0; i < 5; i++ {
		atts = append(atts, types.MessageAttachment{FileName: "full.txt", Content: strings.Repeat("字", deliverableFileContentMaxRunes)})
	}
	atts = append(atts, types.MessageAttachment{FileName: "overflow.txt", Content: "超出的内容"})
	files = buildDeliverableFileContents(atts)
	for i := 0; i < 5; i++ {
		if files[i].ContentNote != "" {
			t.Fatalf("files[%d] 应完整内联: %+v", i, files[i])
		}
	}
	if files[5].Content != "" || files[5].ContentNote == "" {
		t.Fatalf("files[5] 应因合计上限省略: %+v", files[5])
	}
}

// TestHoistOffsetAlignment 验证提升后 req.Attachments 的尾部区间就是数据框
// 交付物附件，dataFrameAttachments 能按 offset 取到对应已处理附件。
func TestHoistOffsetAlignment(t *testing.T) {
	req := &AIChatRequest{
		Attachments: []AIAttachmentUpload{{Data: "TOP", FileName: "top.pdf"}},
		ItemData: json.RawMessage(`{
			"attachments": [
				{"data": "DF1", "file_name": "df1.txt"},
				{"data": "DF2", "file_name": "df2.txt"}
			]
		}`),
	}
	hoistDataFrameUploads(req)
	if req.dataFrameAttachmentOffset != 1 {
		t.Fatalf("offset = %d, want 1（1 个顶层 + 2 个数据框附件）", req.dataFrameAttachmentOffset)
	}
	if len(req.Attachments) != 3 || req.Attachments[1].FileName != "df1.txt" || req.Attachments[2].FileName != "df2.txt" {
		t.Fatalf("attachments = %+v", req.Attachments)
	}
	// 模拟 processUploads 后的同序 processedAttachments。
	req.processedAttachments = types.MessageAttachments{
		{FileName: "top.pdf"}, {FileName: "df1.txt"}, {FileName: "df2.txt"},
	}
	tail := req.dataFrameAttachments()
	if len(tail) != 2 || tail[0].FileName != "df1.txt" || tail[1].FileName != "df2.txt" {
		t.Fatalf("dataFrameAttachments = %+v", tail)
	}
}

// TestHoistOffsetAlignmentDeduped 验证顶层与数据框同内容附件去重后，offset
// 收敛到合法区间（尾部附件数减少不越界）。
func TestHoistOffsetAlignmentDeduped(t *testing.T) {
	req := &AIChatRequest{
		Attachments: []AIAttachmentUpload{{Data: "SAME", FileName: "dup.txt"}},
		ItemData:    json.RawMessage(`{"attachments": [{"data": "SAME", "file_name": "dup.txt"}]}`),
	}
	hoistDataFrameUploads(req)
	if len(req.Attachments) != 1 {
		t.Fatalf("去重后应只剩 1 个附件: %+v", req.Attachments)
	}
	if req.dataFrameAttachmentOffset > len(req.Attachments) {
		t.Fatalf("offset %d 越界（总数 %d）", req.dataFrameAttachmentOffset, len(req.Attachments))
	}
	req.processedAttachments = types.MessageAttachments{{FileName: "dup.txt"}}
	if tail := req.dataFrameAttachments(); len(tail) != 0 {
		t.Fatalf("被去重的数据框附件不应再出现在尾部区间: %+v", tail)
	}
}

// quoteJSON 把字符串编码为 JSON 字符串字面量（测试辅助）。
func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
