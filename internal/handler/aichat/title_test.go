package aichat

// 本文件测试 maybeGenerateSessionTitle 的行为边界：开关关闭不动作、
// 已有标题跳过、无标题时以会话首条用户消息为源异步生成一次。

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// titleSessionService 伪造会话服务：只实现标题生成链路用到的方法。
type titleSessionService struct {
	interfaces.SessionService
	session  *types.Session
	generate chan string // 每次 GenerateTitle 调用向通道发送收到的 modelID
}

func (f *titleSessionService) GetSessionByID(_ context.Context, _ uint64, _ string) (*types.Session, error) {
	return f.session, nil
}

func (f *titleSessionService) GenerateTitle(_ context.Context, session *types.Session, _ []types.Message, modelID string) (string, error) {
	f.generate <- modelID
	session.Title = "自动生成的标题"
	return session.Title, nil
}

func newTitleTestHandler(autoTitleEnabled bool) (*AIChatHandler, *titleSessionService) {
	svc := &titleSessionService{
		session:  &types.Session{ID: "conv-1", Title: ""},
		generate: make(chan string, 1),
	}
	cfg := &config.Config{}
	if autoTitleEnabled {
		cfg.AIChat = &config.AIChatConfig{AutoTitleEnabled: true}
	}
	return &AIChatHandler{config: cfg, sessionService: svc}, svc
}

// expectNoGenerate 断言在给定时间内没有触发标题生成。
func expectNoGenerate(t *testing.T, svc *titleSessionService) {
	t.Helper()
	select {
	case mid := <-svc.generate:
		t.Fatalf("GenerateTitle called unexpectedly with model %q", mid)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestMaybeGenerateSessionTitle(t *testing.T) {
	t.Run("switch off does nothing", func(t *testing.T) {
		h, svc := newTitleTestHandler(false)
		h.maybeGenerateSessionTitle(context.Background(), &AIChatRequest{ConversationID: "conv-1"}, nil, 10000)
		expectNoGenerate(t, svc)
	})

	t.Run("existing title is never modified", func(t *testing.T) {
		h, svc := newTitleTestHandler(true)
		svc.session.Title = "已有标题"
		h.maybeGenerateSessionTitle(context.Background(), &AIChatRequest{ConversationID: "conv-1"}, nil, 10000)
		expectNoGenerate(t, svc)
	})

	t.Run("untitled session generates once", func(t *testing.T) {
		h, svc := newTitleTestHandler(true)
		h.maybeGenerateSessionTitle(context.Background(), &AIChatRequest{ConversationID: "conv-1"}, nil, 10000)
		select {
		case mid := <-svc.generate:
			if mid != "" {
				t.Fatalf("modelID = %q, want empty fallback", mid)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("GenerateTitle was not called")
		}
	})
}
