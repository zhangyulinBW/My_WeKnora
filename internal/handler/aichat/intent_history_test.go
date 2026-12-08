package aichat

// 本文件测试意图分类的最近对话上下文：内部角色过滤、单条/总量截断、
// 当前消息去重，以及 handleMessage 确实把历史送进分类模型且当前消息
// 排在最后（保持「当前这句话为主」）。

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// intentHistoryMessageService 返回预置的会话消息并记录写入的意图消息。
type intentHistoryMessageService struct {
	interfaces.MessageService
	msgs         []*types.Message
	err          error
	created      []*types.Message
	gotSessionID string
	gotLimit     int
}

func (f *intentHistoryMessageService) GetRecentMessagesBySession(
	_ context.Context, sessionID string, limit int,
) ([]*types.Message, error) {
	f.gotSessionID = sessionID
	f.gotLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	return f.msgs, nil
}

func (f *intentHistoryMessageService) CreateMessage(_ context.Context, m *types.Message) (*types.Message, error) {
	m.ID = "msg-history"
	f.created = append(f.created, m)
	return m, nil
}

// recordingIntentHandler 只记录分发到的意图，避免测试触发真实处理流程。
type recordingIntentHandler struct {
	intent  Intent
	handled *[]Intent
}

func (r *recordingIntentHandler) Intent() Intent { return r.intent }

func (r *recordingIntentHandler) Handle(
	_ context.Context, _ *gin.Context, _ *AIChatRequest, _ *types.CustomAgent, _ uint64,
) {
	*r.handled = append(*r.handled, r.intent)
}

// TestLoadIntentHistoryFiltersRolesAndTruncates 校验历史构建只保留
// user/assistant 纯文本、跳过未完成助手消息、按字符截断并去重当前消息。
func TestLoadIntentHistoryFiltersRolesAndTruncates(t *testing.T) {
	longUser := strings.Repeat("旧", intentHistoryMessageMaxRunes+100)
	current := "帮我提交这三份"
	msgs := []*types.Message{
		{Role: "start", Content: `{"page":{"pageType":"processApproval"}}`, IsCompleted: true},
		{Role: "intent", Content: `{"intent":"normal"}`, IsCompleted: true},
		{Role: "user", Content: "帮我找出这个月的未签审任务", IsCompleted: true},
		{Role: "assistant", Content: "已找到 3 条未签审任务。", IsCompleted: true},
		{Role: "approval_context", Content: `{"approvalTaskIndex":[]}`, IsCompleted: true},
		{Role: "user", Content: longUser, IsCompleted: true},
		{Role: "assistant", Content: "半截输出", IsCompleted: false},
		{Role: "user", Content: current, IsCompleted: true}, // 当前消息已落库（重试）
	}
	svc := &intentHistoryMessageService{msgs: msgs}
	h := &AIChatHandler{messageService: svc}

	history := h.loadIntentHistory(context.Background(), &types.Session{ID: "conv-history"}, current)
	if svc.gotSessionID != "conv-history" || svc.gotLimit != intentHistoryFetchLimit {
		t.Fatalf("fetch = (%q, %d), want (%q, %d)",
			svc.gotSessionID, svc.gotLimit, "conv-history", intentHistoryFetchLimit)
	}
	if len(history) != 3 {
		t.Fatalf("history = %+v, want 3 messages (internal/incomplete/current filtered)", history)
	}
	if history[0].Role != "user" || history[0].Content != "帮我找出这个月的未签审任务" {
		t.Fatalf("history[0] = %+v", history[0])
	}
	if history[1].Role != "assistant" || !strings.Contains(history[1].Content, "已找到 3 条") {
		t.Fatalf("history[1] = %+v", history[1])
	}
	runes := []rune(history[2].Content)
	if len(runes) != intentHistoryMessageMaxRunes+1 || runes[len(runes)-1] != '…' {
		t.Fatalf("long message runes = %d, want %d with ellipsis",
			len(runes), intentHistoryMessageMaxRunes+1)
	}
	for _, m := range history {
		if m.Content == "半截输出" || strings.Contains(m.Content, "approvalTaskIndex") ||
			strings.Contains(m.Content, `"intent"`) || strings.Contains(m.Content, "processApproval") {
			t.Fatalf("internal/incomplete message leaked into history: %+v", m)
		}
	}
}

// TestLoadIntentHistoryReturnsNilOnError 保证消息读取失败时分类仍按单轮进行。
func TestLoadIntentHistoryReturnsNilOnError(t *testing.T) {
	h := &AIChatHandler{messageService: &intentHistoryMessageService{err: errors.New("boom")}}
	if got := h.loadIntentHistory(context.Background(), &types.Session{ID: "s"}, "现在呢"); got != nil {
		t.Fatalf("history = %+v, want nil on fetch error", got)
	}
}

// TestLoadIntentHistoryRespectsTotalBudget 校验总量预算：预算不足时优先
// 保留最近的消息，最旧的一轮被丢弃。
func TestLoadIntentHistoryRespectsTotalBudget(t *testing.T) {
	msgs := make([]*types.Message, 5)
	for i := range msgs {
		msgs[i] = &types.Message{
			Role:        "user",
			Content:     strings.Repeat(string(rune('a'+i)), intentHistoryMessageMaxRunes),
			IsCompleted: true,
		}
	}
	h := &AIChatHandler{messageService: &intentHistoryMessageService{msgs: msgs}}
	history := h.loadIntentHistory(context.Background(), &types.Session{ID: "s"}, "current")

	if len(history) != intentHistoryMaxRunes/intentHistoryMessageMaxRunes {
		t.Fatalf("history len = %d, want %d", len(history), intentHistoryMaxRunes/intentHistoryMessageMaxRunes)
	}
	if !strings.HasPrefix(history[0].Content, "b") || !strings.HasPrefix(history[len(history)-1].Content, "e") {
		t.Fatalf("oldest message should be dropped, got first=%q last=%q",
			history[0].Content[:1], history[len(history)-1].Content[:1])
	}
}

// TestHandleMessageClassifiesWithRecentConversation 驱动完整入口：最近对话
// 进入分类提示词、当前消息位于最后并标注为准，分类结果照常分发与落库。
func TestHandleMessageClassifiesWithRecentConversation(t *testing.T) {
	msgs := []*types.Message{
		{Role: "user", Content: "帮我找出这个月的未签审任务", IsCompleted: true},
		{Role: "assistant", Content: "已找到 3 条未签审任务。", IsCompleted: true},
		{Role: "intent", Content: `{"intent":"approval_search"}`, IsCompleted: true},
	}
	msgSvc := &intentHistoryMessageService{msgs: msgs}
	model := &sequenceChatModel{responses: []string{"approval\n"}}
	intentAgent := &types.CustomAgent{
		ID:     "intent-agent",
		Config: types.CustomAgentConfig{ModelID: "intent-model", SystemPrompt: "classify"},
	}
	h := &AIChatHandler{
		config: &config.Config{AIChat: &config.AIChatConfig{
			IntentAgentID:   "intent-agent",
			ApprovalEnabled: true,
		}},
		sessionService:     &approvalSearchSessionService{session: &types.Session{ID: "conv-history", Title: "已有标题", TenantID: 1}},
		messageService:     msgSvc,
		customAgentService: &approvalSearchAgentService{id: "intent-agent", agent: intentAgent},
		modelService:       &approvalSearchModelService{model: model},
		intents:            newIntentRegistry(),
	}
	var handled []Intent
	h.intents.register(&recordingIntentHandler{intent: IntentNormal, handled: &handled})
	h.intents.register(&recordingIntentHandler{intent: IntentApproval, handled: &handled})

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/ai/chat", nil)
	req := &AIChatRequest{
		ConversationID: "conv-history",
		RequestID:      "req-history",
		Message:        "帮我提交这三份",
		Page:           &AIPageContext{PageType: PageTypeProcessApproval},
	}
	h.handleMessage(context.Background(), c, req, intentAgent, 1)

	if len(model.calls) != 1 {
		t.Fatalf("classify model calls = %d, want 1", len(model.calls))
	}
	userContent := model.calls[0][1].Content
	if !strings.Contains(userContent, "帮我找出这个月的未签审任务") ||
		!strings.Contains(userContent, "已找到 3 条未签审任务") {
		t.Fatalf("recent conversation missing from classify prompt: %s", userContent)
	}
	if strings.Contains(userContent, `"intent":"approval_search"`) {
		t.Fatalf("internal intent message leaked into classify prompt: %s", userContent)
	}
	historyIdx := strings.Index(userContent, "已找到 3 条未签审任务")
	currentIdx := strings.LastIndex(userContent, "【当前用户消息】（意图判断以此为准）")
	if currentIdx < 0 || currentIdx < historyIdx {
		t.Fatalf("current message should follow history and be labeled: %s", userContent)
	}
	if !strings.Contains(userContent, "帮我提交这三份") ||
		!strings.Contains(userContent, "页面类型：processApproval") {
		t.Fatalf("current message/page missing from classify prompt: %s", userContent)
	}
	if len(handled) != 1 || handled[0] != IntentApproval {
		t.Fatalf("handled = %+v, want [approval]", handled)
	}
	persisted := false
	for _, m := range msgSvc.created {
		if m.Role == "intent" && strings.Contains(m.Content, `"approval"`) {
			persisted = true
		}
	}
	if !persisted {
		t.Fatalf("persisted intent should be approval: %+v", msgSvc.created)
	}
}
