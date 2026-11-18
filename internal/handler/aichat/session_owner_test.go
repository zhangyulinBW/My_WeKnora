package aichat

// 本文件测试会话归属：ai_chat.session_owner_user_id 配置把会话归属改写为
// 指定 Web 用户（裸 users.id，官方 UI 会话列表可见）；空配置保持调用方
// 作用域（API key 主体）不变；已存在会话的归属不匹配时就地修复。

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// ownerSessionService 记录会话创建与归属改写，支持预置已存在会话。
type ownerSessionService struct {
	interfaces.SessionService
	existing *types.Session
	created  *types.Session
	ownerSet string
}

func (f *ownerSessionService) GetSessionByID(_ context.Context, _ uint64, _ string) (*types.Session, error) {
	if f.existing != nil {
		return f.existing, nil
	}
	return nil, context.Canceled
}

func (f *ownerSessionService) CreateSession(_ context.Context, s *types.Session) (*types.Session, error) {
	f.created = s
	return s, nil
}

func (f *ownerSessionService) SetSessionOwnerID(_ context.Context, _ uint64, _ string, ownerID string) error {
	f.ownerSet = ownerID
	if f.existing != nil {
		f.existing.UserID = ownerID
	}
	return nil
}

func ownerTestHandler(sessionSvc *ownerSessionService, ownerUserID string) *AIChatHandler {
	cfg := &config.AIChatConfig{}
	if ownerUserID != "" {
		cfg = &config.AIChatConfig{SessionOwnerUserID: ownerUserID}
	}
	return &AIChatHandler{
		config:         &config.Config{AIChat: cfg},
		sessionService: sessionSvc,
	}
}

// callerContext 模拟 API key 调用方作用域（SessionOwnerIDFromContext 返回值）。
func callerContext() context.Context {
	return context.WithValue(context.Background(), types.UserIDContextKey, "api_tenant_key:10000:1")
}

func TestGetOrCreateSessionBindsConfiguredOwner(t *testing.T) {
	svc := &ownerSessionService{}
	h := ownerTestHandler(svc, "user-uuid-admin")

	session, err := h.getOrCreateSession(callerContext(), "conv-bind-1", 10000)
	if err != nil || session == nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.created == nil || svc.created.UserID != "user-uuid-admin" {
		t.Fatalf("created session owner = %v, want the configured user", svc.created.UserID)
	}
	if session.UserID != "user-uuid-admin" {
		t.Fatalf("returned session owner = %q", session.UserID)
	}
}

func TestGetOrCreateSessionRepairsExistingOwner(t *testing.T) {
	svc := &ownerSessionService{existing: &types.Session{ID: "conv-bind-2", UserID: "api_tenant_key:10000:1"}}
	h := ownerTestHandler(svc, "user-uuid-admin")

	session, err := h.getOrCreateSession(callerContext(), "conv-bind-2", 10000)
	if err != nil || session == nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.ownerSet != "user-uuid-admin" {
		t.Fatalf("SetSessionOwnerID = %q, want the configured user", svc.ownerSet)
	}
	if session.UserID != "user-uuid-admin" {
		t.Fatalf("repaired session owner = %q", session.UserID)
	}
}

func TestGetOrCreateSessionKeepsCallerScopeWithoutConfig(t *testing.T) {
	svc := &ownerSessionService{}
	h := ownerTestHandler(svc, "")

	session, err := h.getOrCreateSession(callerContext(), "conv-bind-3", 10000)
	if err != nil || session == nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.created == nil || svc.created.UserID != "api_tenant_key:10000:1" {
		t.Fatalf("created session owner = %v, want the caller scope", svc.created.UserID)
	}
	if svc.ownerSet != "" {
		t.Fatalf("SetSessionOwnerID should not run without config, got %q", svc.ownerSet)
	}
}
