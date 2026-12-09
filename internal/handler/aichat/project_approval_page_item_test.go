package aichat

// 本文件测试项目任务汇报的两条页面数据规则：
//   - start 阶段落库的 itemData 是项目回报的会话快照：后续 message 省略该
//     字段时仍能回填并用于回报；
//   - 用户明确要求把当前页面/当前记录作为工作产出或交付物时，后端按既有产出
//     行格式把快照里的页面记录加入草案 deliverables（singleData 当前单保持
//     既有行为）。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// projectApprovalTestMessageService 用 seed 模拟 start 快照消息，并记录本轮
// 追加的消息；GetRecentMessagesBySession 按时间顺序返回 seed + 本轮新增。
type projectApprovalTestMessageService struct {
	interfaces.MessageService
	seed    []*types.Message
	created []*types.Message
	updated []*types.Message
}

func (f *projectApprovalTestMessageService) CreateMessage(_ context.Context, m *types.Message) (*types.Message, error) {
	if m.ID == "" {
		m.ID = "msg-" + string(rune('A'+len(f.created)))
	}
	f.created = append(f.created, m)
	return m, nil
}

func (f *projectApprovalTestMessageService) UpdateMessage(_ context.Context, m *types.Message) error {
	f.updated = append(f.updated, m)
	return nil
}

func (f *projectApprovalTestMessageService) GetRecentMessagesBySession(_ context.Context, _ string, _ int) ([]*types.Message, error) {
	out := make([]*types.Message, 0, len(f.seed)+len(f.created))
	out = append(out, f.seed...)
	out = append(out, f.created...)
	return out, nil
}

// runProjectApprovalMessageFlow 以伪造会话/消息服务驱动项目回报主流程，
// 返回注入 AgentQA 的请求与 SSE 响应体。
func runProjectApprovalMessageFlow(t *testing.T, seed []*types.Message, req *AIChatRequest, final string) (*types.QARequest, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/ai/chat", nil)

	msgSvc := &projectApprovalTestMessageService{seed: seed}
	sessSvc := &approvalFlowSessionService{
		session: &types.Session{ID: req.ConversationID, TenantID: 1},
		final:   final,
	}
	h := &AIChatHandler{
		config: &config.Config{AIChat: &config.AIChatConfig{
			ProjectApprovalEnabled: true,
			ProjectApproval:        &config.AIChatAgentConfig{Name: "project-approval-test"},
		}},
		sessionService:     sessSvc,
		messageService:     msgSvc,
		customAgentService: &errCustomAgentService{},
		modelService:       &errModelService{},
	}
	h.handleProjectApprovalMessage(context.Background(), c, req, nil, 1)
	return sessSvc.qaReq, recorder.Body.String()
}

// projectApprovalDraftFrame 从 SSE 响应中取出 project_approval_draft 终止事件。
func projectApprovalDraftFrame(t *testing.T, body string) *projectApprovalDraftEvent {
	t.Helper()
	var found *projectApprovalDraftEvent
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev projectApprovalDraftEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			continue
		}
		if ev.Type == AIEventProjectApprovalDraft {
			found = &ev
		}
	}
	return found
}

// TestLooksLikePageItemDeliverableRequest 验证「当前页面作为产出/交付物」的
// 识别规则：页面指代 + 交付诉求命中，询问与否定表述不命中。
func TestLooksLikePageItemDeliverableRequest(t *testing.T) {
	cases := []struct {
		message string
		want    bool
	}{
		{"把当前页面作为工作产出", true},
		{"将当前页面作为交付物，加入 deliverables", true},
		{"把当前记录也加入工作产出", true},
		{"这一页算作交付内容", true},
		{"当前页面的产出有哪些？", false},
		{"不要将当前页面作为交付物", false},
		{"当前任务作为交付物", false},
		{"帮我更新一下完成度", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := looksLikePageItemDeliverableRequest(tc.message); got != tc.want {
			t.Errorf("looksLikePageItemDeliverableRequest(%q) = %v, want %v", tc.message, got, tc.want)
		}
	}
}

// TestResolvePageItemDeliverable 验证页面记录作为产出候选的分支：
// singleData 当前单始终候选（工作产出就是页面数据）；projectApproval 页的
// itemData 是回报载荷不参与；其他页面仅在用户明确要求且 itemData 与
// projectTask_itemData 并存时参与。
func TestResolvePageItemDeliverable(t *testing.T) {
	pageItem := json.RawMessage(`{"@aras.id":"PAGE-1"}`)

	if got := resolvePageItemDeliverable(&AIPageContext{PageType: "singleData"}, false, "看看这个", pageItem); string(got) != string(pageItem) {
		t.Fatalf("singleData 当前单应始终作为候选，got %s", got)
	}
	if got := resolvePageItemDeliverable(&AIPageContext{PageType: PageTypeProjectApproval}, true, "把当前页面作为工作产出", pageItem); got != nil {
		t.Fatalf("projectApproval 页的 itemData 不是页面记录，got %s", got)
	}
	if got := resolvePageItemDeliverable(&AIPageContext{PageType: "largeTable"}, true, "把当前页面作为工作产出", pageItem); string(got) != string(pageItem) {
		t.Fatalf("用户明确要求时应把页面记录作为候选，got %s", got)
	}
	if got := resolvePageItemDeliverable(&AIPageContext{PageType: "largeTable"}, false, "把当前页面作为工作产出", pageItem); got != nil {
		t.Fatalf("itemData 是回报载荷（无 projectTask_itemData）时不能当页面记录，got %s", got)
	}
	if got := resolvePageItemDeliverable(&AIPageContext{PageType: "largeTable"}, true, "帮我更新完成度", pageItem); got != nil {
		t.Fatalf("未要求当前页面作为产出时不参与，got %s", got)
	}
}

// TestProjectApprovalBackfillsStartItemDataAndAddsPageDeliverable 验证：
//   - 消息省略 itemData 时从 start 快照回填（结构化上下文带出页面记录）；
//   - 用户要求把当前页面作为工作产出时，页面记录按既有行格式生成产出行。
func TestProjectApprovalBackfillsStartItemDataAndAddsPageDeliverable(t *testing.T) {
	startPayload, err := json.Marshal(map[string]interface{}{
		"page":     map[string]string{"pageType": "largeTable"},
		"itemdata": json.RawMessage(`{"@aras.id":"PAGE-1","@aras.keyed_name":"当前页面记录","@aras.type":"Document","@aras.typeId":"IT_DOC"}`),
	})
	if err != nil {
		t.Fatalf("marshal start payload: %v", err)
	}
	seed := []*types.Message{{Role: "start", Content: string(startPayload)}}
	req := &AIChatRequest{
		Version:        AIProtocolVersion,
		Type:           AIRequestTypeMessage,
		ConversationID: "conv-pa-page",
		RequestID:      "req-pa-page",
		Message:        "把当前页面作为工作产出",
		ProjectTaskItemData: json.RawMessage(`{
			"masterItem": [{"act_id": "A1"}],
			"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1"}],
			"approvalItem": [],
			"approvalDrafts": []
		}`),
	}
	final := `{"message":"已把当前页面记录作为工作产出候选加入草案，请在前端确认。","drafts":[{"activityId":"A1","reporterIdentityId":"R1","form":{}}]}`

	qaReq, body := runProjectApprovalMessageFlow(t, seed, req, final)
	if qaReq == nil {
		t.Fatalf("AgentQA was not invoked: %s", body)
	}
	meta := string(qaReq.Metadata)
	for _, want := range []string{"PAGE-1", `"pageItem"`, `"itemData"`} {
		if !strings.Contains(meta, want) {
			t.Fatalf("QARequest.Metadata missing %q: %s", want, meta)
		}
	}

	ev := projectApprovalDraftFrame(t, body)
	if ev == nil || len(ev.ApprovalDrafts) != 1 || ev.ApprovalDrafts[0].Form == nil {
		t.Fatalf("project_approval_draft 事件缺失或草案不完整: %s", body)
	}
	rows := ev.ApprovalDrafts[0].Form.Deliverables
	if len(rows) != 1 {
		t.Fatalf("deliverables = %d, want 1（当前页面记录生成一行）: %s", len(rows), body)
	}
	row := string(rows[0])
	for _, want := range []string{"PAGE-1", `"ownerIdentityId":"R1"`, `"action":"add"`, `"relatedId":"PAGE-1"`} {
		if !strings.Contains(row, want) {
			t.Fatalf("产出行格式/内容缺失 %q: %s", want, row)
		}
	}
}

// TestProjectApprovalSingleDataPageItemFromStart 复现真实场景：页面类型为
// singleData、消息只带 projectTask_itemData（页面记录只在 start），回报任务
// 时当前页面数据应作为工作产出进入 deliverables——即使消息没有出现「工作
// 产出/交付物」等关键词（singleData 当前单始终是产出候选）。
func TestProjectApprovalSingleDataPageItemFromStart(t *testing.T) {
	startPayload, err := json.Marshal(map[string]interface{}{
		"page":     map[string]string{"pageType": "singleData"},
		"itemdata": json.RawMessage(`{"masterItem":{"@aras.id":"PAGE-1","@aras.keyed_name":"2407-000001--1aa01 新品開發計劃表","@aras.type":"Document","@aras.typeId":"IT_DOC","major_rev":"A","generation":"3"}}`),
	})
	if err != nil {
		t.Fatalf("marshal start payload: %v", err)
	}
	seed := []*types.Message{{Role: "start", Content: string(startPayload)}}
	req := &AIChatRequest{
		Version:        AIProtocolVersion,
		Type:           AIRequestTypeMessage,
		ConversationID: "conv-pa-single",
		RequestID:      "req-pa-single",
		Page:           &AIPageContext{PageType: "singleData"},
		Message:        "帮我生成本轮回报草案",
		ProjectTaskItemData: json.RawMessage(`{
			"masterItem": [{"act_id": "A1"}],
			"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1"}],
			"approvalItem": [],
			"approvalDrafts": []
		}`),
	}
	final := `{"message":"已生成本轮回报草案，当前页面数据已作为工作产出候选加入。","drafts":[{"activityId":"A1","reporterIdentityId":"R1","form":{}}]}`

	qaReq, body := runProjectApprovalMessageFlow(t, seed, req, final)
	if qaReq == nil {
		t.Fatalf("AgentQA was not invoked: %s", body)
	}
	if meta := string(qaReq.Metadata); !strings.Contains(meta, "PAGE-1") || !strings.Contains(meta, `"pageItem"`) {
		t.Fatalf("start 的页面记录未进入结构化上下文: %s", meta)
	}
	ev := projectApprovalDraftFrame(t, body)
	if ev == nil || len(ev.ApprovalDrafts) != 1 || ev.ApprovalDrafts[0].Form == nil {
		t.Fatalf("project_approval_draft 事件缺失或草案不完整: %s", body)
	}
	rows := ev.ApprovalDrafts[0].Form.Deliverables
	if len(rows) != 1 {
		t.Fatalf("deliverables = %d, want 1（singleData 当前页面数据应进入工作产出）: %s", len(rows), body)
	}
	row := string(rows[0])
	for _, want := range []string{"PAGE-1", `"relatedId":"PAGE-1"`, `"action":"add"`, `"ownerIdentityId":"R1"`} {
		if !strings.Contains(row, want) {
			t.Fatalf("产出行格式/内容缺失 %q: %s", want, row)
		}
	}
}

// TestProjectApprovalUsesStartItemDataAsReportPayload 验证 start 直接提供
// 四数组回报载荷（projectApproval 页）时，后续消息省略 itemData 仍能生成草案。
func TestProjectApprovalUsesStartItemDataAsReportPayload(t *testing.T) {
	startPayload, err := json.Marshal(map[string]interface{}{
		"page": map[string]string{"pageType": PageTypeProjectApproval},
		"itemdata": json.RawMessage(`{
			"masterItem": [{"act_id": "A1"}],
			"approvalConfig": [{"activityId": "A1", "reporterIdentityId": "R1"}],
			"approvalItem": [],
			"approvalDrafts": []
		}`),
	})
	if err != nil {
		t.Fatalf("marshal start payload: %v", err)
	}
	seed := []*types.Message{{Role: "start", Content: string(startPayload)}}
	req := &AIChatRequest{
		Version:        AIProtocolVersion,
		Type:           AIRequestTypeMessage,
		ConversationID: "conv-pa-start",
		RequestID:      "req-pa-start",
		Message:        "帮我生成回报草案",
	}
	final := `{"message":"已根据 start 快照的数据生成回报草案。","drafts":[{"activityId":"A1","reporterIdentityId":"R1","form":{}}]}`

	qaReq, body := runProjectApprovalMessageFlow(t, seed, req, final)
	if qaReq == nil {
		t.Fatalf("AgentQA was not invoked: %s", body)
	}
	meta := string(qaReq.Metadata)
	for _, want := range []string{`"masterItem"`, `"activeTasks"`, `"pageType":"projectApproval"`} {
		if !strings.Contains(meta, want) {
			t.Fatalf("QARequest.Metadata missing %q: %s", want, meta)
		}
	}
	if ev := projectApprovalDraftFrame(t, body); ev == nil || len(ev.ApprovalDrafts) != 1 {
		t.Fatalf("start itemData 快照回填后应生成草案: %s", body)
	}
}

// TestBuildGeneratedDeliverablesPageItemMasterItemWrapper 验证 singleData
// 页面数据框包装 {"masterItem": {...record...}} 会被解包，真实记录生成产出行；
// 嵌套包装与数组同样适用。
func TestBuildGeneratedDeliverablesPageItemMasterItemWrapper(t *testing.T) {
	pageItem := json.RawMessage(`{"masterItem":{
		"@aras.id":"PAGE-1",
		"@aras.keyed_name":"2412-000021--1ss01 Openlink测试数据--文档",
		"@aras.type":"Document",
		"@aras.typeId":"IT_DOC"
	}}`)
	rows := buildGeneratedDeliverables(nil, pageItem, "OWNER1")
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1（masterItem 包装应解包）", len(rows))
	}
	var row map[string]interface{}
	if err := json.Unmarshal(rows[0], &row); err != nil {
		t.Fatalf("unmarshal row: %v", err)
	}
	if row["relatedId"] != "PAGE-1" || row["name"] != "2412-000021--1ss01 Openlink测试数据--文档" ||
		row["relatedType"] != "Document" || row["relatedTypeId"] != "IT_DOC" {
		t.Fatalf("解包后的产出字段错误: %v", row)
	}
	raw, ok := row["raw"].(map[string]interface{})
	if !ok {
		t.Fatalf("raw 应为额外资讯包装对象: %v", row["raw"])
	}
	if raw["itemId"] != "PAGE-1" || raw["label"] != "2412-000021--1ss01 Openlink测试数据--文档" ||
		raw["itemTypeId"] != "IT_DOC" || raw["itemTypeName"] != "Document" {
		t.Fatalf("raw 包装字段错误: %v", raw)
	}
	inner, ok := raw["itemData"].(map[string]interface{})
	if !ok || inner["@aras.id"] != "PAGE-1" {
		t.Fatalf("raw.itemData 应为解包后的真实记录: %v", raw["itemData"])
	}
}

// TestBuildGeneratedDeliverablesPageItemArray 验证页面记录为数组（表格页）时
// 每个元素各生成一行产出候选。
func TestBuildGeneratedDeliverablesPageItemArray(t *testing.T) {
	pageItem := json.RawMessage(`[
		{"@aras.id": "PAGE-1", "@aras.keyed_name": "第一行"},
		{"@aras.id": "PAGE-2", "@aras.keyed_name": "第二行"}
	]`)
	rows := buildGeneratedDeliverables(nil, pageItem, "OWNER1")
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for i, want := range []string{"PAGE-1", "PAGE-2"} {
		var row map[string]interface{}
		if err := json.Unmarshal(rows[i], &row); err != nil {
			t.Fatalf("unmarshal row %d: %v", i, err)
		}
		if row["relatedId"] != want {
			t.Fatalf("row %d relatedId = %v, want %s", i, row["relatedId"], want)
		}
	}
}
