package aichat

// 本文件测试「带附件/图片的搜索条件生成」：largeTable 上带上传的消息仍
// 交给意图模型分类，判为 search 时附件与图片随 QARequest 注入搜索流程
// （含 need_search_context → search_context 两阶段路径）；判为 normal 不强制，
// 仅附件无文本、非 largeTable 页面的请求保持原有的 normal 归属。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	uploadSearchConvID = "conv-search-uploads"
	uploadImageURI     = "data:image/png;base64,iVBORw0KGgo="
	uploadSearchFinal  = `{"message":"已整理出 1 条搜索条件，请确认。","conditions":[],"searchBody":{"itemTypeId":"Part",` +
		`"filters":[{"property":"name","condition":"eq","value":"*螺丝*"}]}}`
)

// countingChatModel 在 fakeSuggestChatModel 的基础上统计分类调用次数，
// 用于区分「交给意图模型分类」与「不分类直接归 normal」。
type countingChatModel struct {
	fakeSuggestChatModel
	calls int
}

func (f *countingChatModel) Chat(_ context.Context, _ []chat.Message, _ *chat.ChatOptions) (*types.ChatResponse, error) {
	f.calls++
	return &types.ChatResponse{Content: f.resp}, nil
}

// captureIntentHandler 只记录分发次数，不执行真实流程，用于断言路由结果。
type captureIntentHandler struct {
	intent     Intent
	dispatched map[Intent]int
}

func (h *captureIntentHandler) Intent() Intent { return h.intent }

func (h *captureIntentHandler) Handle(
	_ context.Context,
	_ *gin.Context,
	_ *AIChatRequest,
	_ *types.CustomAgent,
	_ uint64,
) {
	h.dispatched[h.intent]++
}

// searchUploadMessageService 在 approvalFlowMessageService 的基础上返回预设的
// 历史消息（start 上下文），其余落库行为沿用。
type searchUploadMessageService struct {
	approvalFlowMessageService
	recent []*types.Message
}

func (f *searchUploadMessageService) GetRecentMessagesBySession(_ context.Context, _ string, _ int) ([]*types.Message, error) {
	return f.recent, nil
}

// searchUploadHarness 驱动一轮 largeTable 带附件消息所需的全部伪造依赖。
type searchUploadHarness struct {
	h          *AIChatHandler
	mainAgent  *types.CustomAgent
	msgSvc     *searchUploadMessageService
	sessSvc    *approvalFlowSessionService
	classifier *countingChatModel
	dispatched map[Intent]int
}

// newSearchUploadHarness 构造 harness。realSearch 为 true 时 search 意图走
// 真实的搜索草稿流程（AgentQA 由伪会话服务代替），否则所有意图只记录分发。
func newSearchUploadHarness(cfg *config.AIChatConfig, startMessage *types.Message, classified string, realSearch bool) *searchUploadHarness {
	intentAgent := &types.CustomAgent{
		ID:     guardIntentAgentID,
		Config: types.CustomAgentConfig{ModelID: "intent-model", SystemPrompt: "classify"},
	}
	mainAgent := &types.CustomAgent{
		ID:     defaultAIAgentID,
		Config: types.CustomAgentConfig{ModelID: "main-model", SystemPrompt: "main"},
	}
	classifier := &countingChatModel{fakeSuggestChatModel: fakeSuggestChatModel{resp: classified}}
	dispatched := make(map[Intent]int)
	harness := &searchUploadHarness{
		mainAgent: mainAgent,
		msgSvc:    &searchUploadMessageService{},
		sessSvc: &approvalFlowSessionService{
			session: &types.Session{ID: uploadSearchConvID, TenantID: 1},
			final:   uploadSearchFinal,
		},
		classifier: classifier,
		dispatched: dispatched,
	}
	if startMessage != nil {
		harness.msgSvc.recent = []*types.Message{startMessage}
	}
	harness.h = &AIChatHandler{
		config:         &config.Config{AIChat: cfg},
		sessionService: harness.sessSvc,
		messageService: harness.msgSvc,
		customAgentService: &guardAgentService{
			intentID:    guardIntentAgentID,
			intentAgent: intentAgent,
			mainAgent:   mainAgent,
		},
		modelService: &fakeSuggestModelService{model: classifier},
		intents:      newIntentRegistry(),
		actions:      make(map[string]*pendingAction),
	}
	for _, intent := range []Intent{
		IntentNormal, IntentSearch, IntentApproval, IntentApprovalSearch,
		IntentProjectApproval, IntentProjectApprovalSearch, IntentSkill,
	} {
		if intent == IntentSearch && realSearch {
			harness.h.intents.register(&searchIntentHandler{h: harness.h})
			continue
		}
		harness.h.intents.register(&captureIntentHandler{intent: intent, dispatched: dispatched})
	}
	return harness
}

// uploadedRequest 构造 Chat 入口处理完上传之后的 message 请求：一张图片加
// 一个文件附件（已落存储形态），页面类型与文字由参数指定。
func uploadedRequest(pageType, message string) *AIChatRequest {
	req := &AIChatRequest{
		Type:           AIRequestTypeMessage,
		Version:        AIProtocolVersion,
		ConversationID: uploadSearchConvID,
		RequestID:      "req-search-uploads",
		Message:        message,
		Page:           &AIPageContext{TabID: "tab-1", PageType: pageType, ItemTypeID: "Part", ItemTypeName: "Part"},
	}
	req.processedImages = types.MessageImages{{URL: "local://attachments/chat-images/a.png"}}
	req.imageURLs = []string{uploadImageURI}
	req.imageDescription = "图中列出三个零件编号"
	req.processedAttachments = types.MessageAttachments{{FileName: "parts.txt", Content: "PART-001"}}
	req.hasUploads = true
	return req
}

// searchUploadStartMessage 是 largeTable 页签的 start 上下文：已同步可搜索字段，
// 使搜索走「直接生成条件」的快捷路径。
func searchUploadStartMessage() *types.Message {
	start := map[string]interface{}{
		"page": map[string]interface{}{
			"tabId": "tab-1", "pageType": "largeTable",
			"itemTypeId": "Part", "itemTypeName": "Part", "contextVersion": "v1",
		},
		"searchBody":   map[string]interface{}{"itemTypeId": "Part", "filters": []interface{}{}},
		"searchFields": []map[string]interface{}{{"name": "name", "label": "名称", "type": "text"}},
	}
	b, _ := json.Marshal(start)
	return &types.Message{ID: "msg-start", SessionID: uploadSearchConvID, Role: "start", Content: string(b)}
}

func newSearchUploadContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/ai/chat", nil)
	return c, recorder
}

// assertSearchUploadsInjected 校验进入引擎的 QARequest 携带第一阶段处理好的
// 图片与附件，且 Query 保持用户原话。
func assertSearchUploadsInjected(t *testing.T, qaReq *types.QARequest, wantQuery string) {
	t.Helper()
	if qaReq == nil {
		t.Fatal("AgentQA was not invoked")
	}
	if qaReq.Query != wantQuery {
		t.Fatalf("Query = %q, want %q", qaReq.Query, wantQuery)
	}
	if len(qaReq.ImageURLs) != 1 || qaReq.ImageURLs[0] != uploadImageURI {
		t.Fatalf("ImageURLs = %v, want the uploaded image data URI", qaReq.ImageURLs)
	}
	if qaReq.ImageDescription != "图中列出三个零件编号" {
		t.Fatalf("ImageDescription = %q", qaReq.ImageDescription)
	}
	if len(qaReq.Attachments) != 1 || qaReq.Attachments[0].FileName != "parts.txt" {
		t.Fatalf("Attachments = %+v, want the uploaded text file", qaReq.Attachments)
	}
}

func TestUploadsGoThroughIntent(t *testing.T) {
	newReq := func(pageType, message string) *AIChatRequest {
		return &AIChatRequest{
			Message: message,
			Page:    &AIPageContext{TabID: "tab-1", PageType: pageType},
		}
	}
	cases := []struct {
		name      string
		enabled   bool
		req       *AIChatRequest
		wantClass bool
	}{
		{"largeTable 带文本仍分类", true, newReq("largeTable", "按图里的编号筛一下"), true},
		{"搜索开关关闭不分类", false, newReq("largeTable", "按图里的编号筛一下"), false},
		{"仅附件无文本不分类", true, newReq("largeTable", "  "), false},
		{"非 largeTable 页面不分类", true, newReq("singleData", "按图里的编号筛一下"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &AIChatHandler{config: &config.Config{AIChat: &config.AIChatConfig{SearchEnabled: tc.enabled}}}
			if got := h.uploadsGoThroughIntent(context.Background(), tc.req, 1); got != tc.wantClass {
				t.Fatalf("uploadsGoThroughIntent = %v, want %v", got, tc.wantClass)
			}
		})
	}
}

// TestHandleMessageRoutesUploadsByIntent 验证带附件消息的路由仍由意图模型
// 决定：判为 search 才进搜索流程，判为 normal 不强制；没有分类依据的请求
// （仅附件无文本、非 largeTable 页面）不调用模型，直接归 normal；skill 兜底
// 与分析类守卫照常生效。
func TestHandleMessageRoutesUploadsByIntent(t *testing.T) {
	cases := []struct {
		name       string
		classified string
		skill      bool
		pageType   string
		message    string
		withExcel  bool
		want       Intent
		wantCalls  int
	}{
		{"判为 search 则进搜索", "search", false, "largeTable", "按图里的编号筛一下", false, IntentSearch, 1},
		{"判为 normal 不强制搜索", "normal", false, "largeTable", "按图里的编号筛一下", false, IntentNormal, 1},
		{"仅附件无文本归 normal", "search", false, "largeTable", "", false, IntentNormal, 0},
		{"非 largeTable 归 normal", "search", false, "singleData", "按图里的编号筛一下", false, IntentNormal, 0},
		{"Excel 转换仍判 skill", "normal", true, "largeTable", "把这个表格转成网页", true, IntentSkill, 1},
		{"统计类表述仍归 normal", "search", false, "largeTable", "统计图里零件的数量", false, IntentNormal, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := newSearchUploadHarness(&config.AIChatConfig{
				SearchEnabled: true,
				SkillEnabled:  tc.skill,
				IntentAgentID: guardIntentAgentID,
			}, nil, tc.classified, false)
			req := uploadedRequest(tc.pageType, tc.message)
			if tc.withExcel {
				req.Attachments = []AIAttachmentUpload{{Data: "aGk=", FileName: "parts.xlsx"}}
			}
			c, _ := newSearchUploadContext()

			harness.h.handleMessage(context.Background(), c, req, harness.mainAgent, 1)

			if harness.dispatched[tc.want] != 1 || len(harness.dispatched) != 1 {
				t.Fatalf("dispatched = %v, want only %s once", harness.dispatched, tc.want)
			}
			if harness.classifier.calls != tc.wantCalls {
				t.Fatalf("intent model calls = %d, want %d", harness.classifier.calls, tc.wantCalls)
			}
		})
	}
}

// TestSearchDraftReceivesUploads 验证快捷路径（start 已带 searchFields）：
// 带附件的消息被判为 search 后，图片与附件随 QARequest 进入 search agent，
// 并照常发出 search_draft；用户消息落库时保留附件。
func TestSearchDraftReceivesUploads(t *testing.T) {
	harness := newSearchUploadHarness(&config.AIChatConfig{
		SearchEnabled: true,
		IntentAgentID: guardIntentAgentID,
	}, searchUploadStartMessage(), "search", true)
	req := uploadedRequest("largeTable", "按图里的编号筛一下")
	c, recorder := newSearchUploadContext()

	harness.h.handleMessage(context.Background(), c, req, harness.mainAgent, 1)

	assertSearchUploadsInjected(t, harness.sessSvc.qaReq, "按图里的编号筛一下")

	frames := parseSSEFrames(t, recorder.Body.String())
	if len(frames) != 1 || frames[0].Type != AIEventSearchDraft {
		t.Fatalf("frames = %+v, want a single search_draft", frames)
	}
	var userMsg *types.Message
	for _, m := range harness.msgSvc.created {
		if m.Role == "user" {
			userMsg = m
		}
	}
	if userMsg == nil || len(userMsg.Images) != 1 || len(userMsg.Attachments) != 1 {
		t.Fatalf("persisted user message should carry the upload: %+v", userMsg)
	}
}

// TestSearchContextKeepsUploads 验证两阶段路径：start 未带 searchFields 时，
// 第一阶段只回 need_search_context，第二阶段 search_context 请求不经过上传
// 处理，附件靠 pendingAction 回填后才进入 search agent。
func TestSearchContextKeepsUploads(t *testing.T) {
	harness := newSearchUploadHarness(&config.AIChatConfig{
		SearchEnabled: true,
		IntentAgentID: guardIntentAgentID,
	}, nil, "search", true)
	req := uploadedRequest("largeTable", "按图里的编号筛一下")
	c, recorder := newSearchUploadContext()

	harness.h.handleMessage(context.Background(), c, req, harness.mainAgent, 1)

	frames := parseSSEFrames(t, recorder.Body.String())
	if len(frames) != 1 || frames[0].Type != AIEventNeedSearchContext || frames[0].ActionID == "" {
		t.Fatalf("frames = %+v, want a need_search_context frame with actionId", frames)
	}

	ctxReq := &AIChatRequest{
		Type:           AIRequestTypeSearchContext,
		Version:        AIProtocolVersion,
		ConversationID: uploadSearchConvID,
		RequestID:      "req-search-uploads-context",
		ActionID:       frames[0].ActionID,
		SearchFields:   []AISearchField{{Name: "name", Label: "名称", Type: "text"}},
	}
	c2, recorder2 := newSearchUploadContext()
	harness.h.handleSearchContext(context.Background(), c2, ctxReq, harness.mainAgent, 1)

	// 第二阶段请求自身不带消息与附件：两者都从第一阶段回填。
	assertSearchUploadsInjected(t, harness.sessSvc.qaReq, "按图里的编号筛一下")
	if !strings.Contains(recorder2.Body.String(), `"type":"`+AIEventSearchDraft+`"`) {
		t.Fatalf("second stage should emit search_draft, got: %s", recorder2.Body.String())
	}
}
