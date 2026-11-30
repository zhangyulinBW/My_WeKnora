package aichat

// 本文件测试回报任务自己的交付物（数据框内平铺的 additionalItems /
// attachments / images）：
//   - 数据框内平铺字段优先于请求顶层同名字段；
//   - 平铺字段全部缺失时由顶层字段合成一份，文件/图片只保留元数据、
//     不复制 base64；
//   - 平铺字段出现但为空表示本任务明确没有交付物，不回退到外部公共资料；
//   - 产出行只从数据框内 additionalItems 生成，且注入时保留数据框其余字段。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// TestProjectApprovalDataFlatDeliverablesBinding 验证数据框内的平铺交付物
// 字段能按协议解析，不影响四数组字段。
func TestProjectApprovalDataFlatDeliverablesBinding(t *testing.T) {
	data := mustProjectData(t, `{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [],
		"approvalItem": [],
		"approvalDrafts": [],
		"additionalItems": [{"id": "INT-1", "label": "内部交付物"}],
		"attachments": [{"file_name": "spec.pdf", "file_size": 12}],
		"images": [{"url": "resource://img.png", "caption": "截图"}]
	}`)
	if !strings.Contains(string(data.AdditionalItems), "INT-1") {
		t.Fatalf("additionalItems = %s", data.AdditionalItems)
	}
	if !strings.Contains(string(data.Attachments), "spec.pdf") {
		t.Fatalf("attachments = %s", data.Attachments)
	}
	if !strings.Contains(string(data.Images), "img.png") {
		t.Fatalf("images = %s", data.Images)
	}
	if len(data.MasterItem) != 1 {
		t.Fatalf("masterItem = %d, want 1", len(data.MasterItem))
	}
}

// TestResolveReportDeliverablesFlatFieldsWin 验证数据框内平铺字段存在时，
// 顶层公共 additionalItems 不参与本任务的交付物，产出行只来自内部平铺字段。
func TestResolveReportDeliverablesFlatFieldsWin(t *testing.T) {
	raw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"additionalItems": [{"id": "INT-1", "label": "内部交付物"}]
	}`)
	req := &AIChatRequest{AdditionalItems: json.RawMessage(`[{"id":"EXT-1","label":"外部公共资讯"}]`)}
	rd := resolveReportDeliverables(raw, req)
	if rd == nil || !strings.Contains(string(rd.AdditionalItems), "INT-1") {
		t.Fatalf("应优先使用数据框内平铺字段，got %+v", rd)
	}
	if strings.Contains(string(rd.AdditionalItems), "EXT-1") {
		t.Fatalf("平铺字段不得混入顶层公共 additionalItems: %s", rd.AdditionalItems)
	}
	rows := buildGeneratedDeliverables(rd.AdditionalItems, nil, "OWNER1")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	var row map[string]interface{}
	if err := json.Unmarshal(rows[0], &row); err != nil {
		t.Fatalf("unmarshal row: %v", err)
	}
	if row["relatedId"] != "INT-1" {
		t.Fatalf("relatedId = %v, want INT-1", row["relatedId"])
	}
}

// TestResolveReportDeliverablesSynthesizesFromTopLevel 验证平铺字段全部缺失
// 时由顶层公共字段合成：额外资讯保留原文，附件/图片只保留元数据，base64
// 正文不进入数据框。
func TestResolveReportDeliverablesSynthesizesFromTopLevel(t *testing.T) {
	req := &AIChatRequest{
		AdditionalItems: json.RawMessage(`[{"id":"EXT-1","label":"外部公共资讯"}]`),
		processedAttachments: types.MessageAttachments{{
			ID:       "DOC-1",
			URL:      "provider://secret",
			FileName: "spec.pdf",
			FileType: ".pdf",
			FileSize: 1024,
			Content:  "附件正文不应复制进数据框交付物字段",
		}},
		processedImages: types.MessageImages{{
			URL:     "resource://img.png",
			Caption: "截图说明",
		}},
	}
	rd := resolveReportDeliverables(json.RawMessage(`{}`), req)
	if rd == nil {
		t.Fatal("顶层字段存在时应合成平铺交付物")
	}
	if !strings.Contains(string(rd.AdditionalItems), "EXT-1") {
		t.Fatalf("additionalItems = %s", rd.AdditionalItems)
	}
	attachments := string(rd.Attachments)
	for _, banned := range []string{"provider://secret", "附件正文"} {
		if strings.Contains(attachments, banned) {
			t.Fatalf("附件元数据不得包含 %q: %s", banned, attachments)
		}
	}
	if !strings.Contains(attachments, "spec.pdf") || !strings.Contains(attachments, "DOC-1") {
		t.Fatalf("附件元数据缺字段: %s", attachments)
	}
	images := string(rd.Images)
	if !strings.Contains(images, "img.png") || !strings.Contains(images, "截图说明") {
		t.Fatalf("图片元数据缺字段: %s", images)
	}
}

// TestResolveReportDeliverablesEmptyFlatFieldBlocksFallback 验证平铺字段出现
// 但为空（[]）代表本任务明确没有交付物：即使顶层有公共额外资讯，也不生成
// 产出候选。
func TestResolveReportDeliverablesEmptyFlatFieldBlocksFallback(t *testing.T) {
	raw := json.RawMessage(`{"additionalItems": []}`)
	req := &AIChatRequest{AdditionalItems: json.RawMessage(`[{"id":"EXT-1"}]`)}
	rd := resolveReportDeliverables(raw, req)
	if rd == nil {
		t.Fatal("平铺字段存在时仍应返回非 nil，表示任务自己的交付物定义")
	}
	if strings.Contains(string(rd.AdditionalItems), "EXT-1") {
		t.Fatalf("平铺字段为空时不得回填顶层 additionalItems: %s", rd.AdditionalItems)
	}
	if rows := buildGeneratedDeliverables(rd.AdditionalItems, nil, "OWNER1"); len(rows) != 0 {
		t.Fatalf("空平铺字段不应生成产出行: %d", len(rows))
	}
}

// TestWithFlatReportDeliverablesPreservesDataAndStripsBase64 验证注入平铺字段
// 时保留数据框其余字段、不产生 reportDeliverables 包装键，附件/图片的 data
// 正文被剥离、可读元数据保留。
func TestWithFlatReportDeliverablesPreservesDataAndStripsBase64(t *testing.T) {
	raw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [],
		"approvalItem": [],
		"approvalDrafts": [],
		"unknownField": {"k": 1},
		"attachments": [{"data":"BASE64-CONTENT","file_name":"old.pdf"}]
	}`)
	rd := normalizeReportDeliverables(&projectReportDeliverables{
		AdditionalItems: json.RawMessage(`[{"id":"INT-1"}]`),
		Attachments:     json.RawMessage(`[{"data":"BASE64-CONTENT","file_name":"spec.pdf","file_size":"12"}]`),
		Images:          json.RawMessage(`[{"data":"data:image/png;base64,AAAA","url":"resource://img.png","caption":"截图"}]`),
	})
	out, err := withFlatReportDeliverables(raw, rd)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("decode injected: %v", err)
	}
	if _, ok := obj["reportDeliverables"]; ok {
		t.Fatalf("不得产生 reportDeliverables 包装键: %s", out)
	}
	if _, ok := obj["unknownField"]; !ok {
		t.Fatalf("其余字段必须保留: %s", out)
	}
	if !strings.Contains(string(obj["masterItem"]), "A1") {
		t.Fatalf("masterItem 必须保留: %s", out)
	}
	flat := string(out)
	for _, banned := range []string{"BASE64-CONTENT", "data:image/png"} {
		if strings.Contains(flat, banned) {
			t.Fatalf("平铺字段不得携带 base64 正文 %q: %s", banned, flat)
		}
	}
	if !strings.Contains(string(obj["attachments"]), "spec.pdf") || !strings.Contains(string(obj["images"]), "img.png") {
		t.Fatalf("平铺字段应保留文件/图片元数据: %s", out)
	}
}

// TestAssembleProjectApprovalDraftsPrefersFlatDeliverables 验证两种页面
// 数据源共用同一套产出逻辑：projectApproval 的 itemData 与其他页面的
// projectTask_itemData 都会优先读取数据框内平铺字段，字段缺失时才用顶层
// 公共资料。
func TestAssembleProjectApprovalDraftsPrefersFlatDeliverables(t *testing.T) {
	modelDrafts := []projectApprovalModelDraft{{
		ActivityID:         "A1",
		ReporterIdentityID: "R1",
		Form:               &projectApprovalModelForm{},
	}}
	internalRaw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1"}],
		"approvalItem": [],
		"approvalDrafts": [],
		"additionalItems": [{"id": "INT-1", "label": "内部交付物"}]
	}`)
	internalData := mustProjectData(t, string(internalRaw))
	external := json.RawMessage(`[{"id":"EXT-1","label":"外部公共资讯"}]`)

	internalRD := resolveReportDeliverables(internalRaw, &AIChatRequest{AdditionalItems: external})
	drafts := assembleProjectApprovalDrafts(modelDrafts, buildProjectTaskSet(internalData), internalRD.AdditionalItems, nil)
	if len(drafts) != 1 || drafts[0].Form == nil || len(drafts[0].Form.Deliverables) != 1 {
		t.Fatalf("平铺字段应生成 1 行产出，got %+v", drafts)
	}
	if !strings.Contains(string(drafts[0].Form.Deliverables[0]), "INT-1") {
		t.Fatalf("产出应来自平铺字段: %s", drafts[0].Form.Deliverables[0])
	}

	legacyRaw := json.RawMessage(`{
		"masterItem": [{"act_id": "A1"}],
		"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1"}],
		"approvalItem": [],
		"approvalDrafts": []
	}`)
	legacyData := mustProjectData(t, string(legacyRaw))
	legacyRD := resolveReportDeliverables(legacyRaw, &AIChatRequest{AdditionalItems: external})
	if legacyRD == nil {
		t.Fatal("平铺字段缺失时应由顶层 additionalItems 合成")
	}
	drafts = assembleProjectApprovalDrafts(modelDrafts, buildProjectTaskSet(legacyData), legacyRD.AdditionalItems, nil)
	if len(drafts) != 1 || drafts[0].Form == nil || len(drafts[0].Form.Deliverables) != 1 {
		t.Fatalf("平铺字段缺失时应按旧规则生成 1 行产出，got %+v", drafts)
	}
	if !strings.Contains(string(drafts[0].Form.Deliverables[0]), "EXT-1") {
		t.Fatalf("旧规则产出应来自顶层 additionalItems: %s", drafts[0].Form.Deliverables[0])
	}
}
