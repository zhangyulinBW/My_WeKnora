package aichat

// 本文件测试会话归属：ai_chat 会话按真实调用者作用域归属，不再由配置改写。
// Bearer 用户 -> 该用户 users.id（仅本人可见）；X-API-Key -> key 作用域
// （"api_tenant_key:<租户>:<keyID>"，租户 Admin+ 在「API 会话」桶可见）。
// 已存在会话的归属不匹配时就地修复为当前调用方作用域。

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

func ownerTestHandler(sessionSvc *ownerSessionService) *AIChatHandler {
	return &AIChatHandler{
		config:         &config.Config{AIChat: &config.AIChatConfig{}},
		sessionService: sessionSvc,
	}
}

// apiKeyCallerContext 模拟 X-API-Key 调用方作用域（SessionOwnerIDFromContext 返回值）。
func apiKeyCallerContext() context.Context {
	return context.WithValue(context.Background(), types.UserIDContextKey, "api_tenant_key:10000:1")
}

// webCallerContext 模拟 Bearer Web 用户调用。
func webCallerContext(userID string) context.Context {
	ctx := context.WithValue(context.Background(), types.UserIDContextKey, userID)
	return types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
}

func TestGetOrCreateSessionUsesAPIKeyScope(t *testing.T) {
	svc := &ownerSessionService{}
	h := ownerTestHandler(svc)

	session, err := h.getOrCreateSession(apiKeyCallerContext(), "conv-bind-1", 10000)
	if err != nil || session == nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.created == nil || svc.created.UserID != "api_tenant_key:10000:1" {
		t.Fatalf("created session owner = %v, want the API key scope", svc.created.UserID)
	}
	if session.UserID != "api_tenant_key:10000:1" {
		t.Fatalf("returned session owner = %q", session.UserID)
	}
}

func TestGetOrCreateSessionUsesWebUserIdentity(t *testing.T) {
	svc := &ownerSessionService{}
	h := ownerTestHandler(svc)

	session, err := h.getOrCreateSession(webCallerContext("user-uuid-user1"), "conv-bind-2", 10000)
	if err != nil || session == nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.created == nil || svc.created.UserID != "user-uuid-user1" {
		t.Fatalf("created session owner = %v, want the caller user id", svc.created.UserID)
	}
	if session.UserID != "user-uuid-user1" {
		t.Fatalf("returned session owner = %q", session.UserID)
	}
}

func TestGetOrCreateSessionRepairsLegacyBoundOwner(t *testing.T) {
	// 早期 session_owner_user_id 绑定产生的会话（裸 users.id），
	// 由当前 API key 调用方接管回自己的作用域。
	svc := &ownerSessionService{existing: &types.Session{ID: "conv-bind-3", UserID: "user-uuid-admin"}}
	h := ownerTestHandler(svc)

	session, err := h.getOrCreateSession(apiKeyCallerContext(), "conv-bind-3", 10000)
	if err != nil || session == nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.ownerSet != "api_tenant_key:10000:1" {
		t.Fatalf("SetSessionOwnerID = %q, want the caller scope", svc.ownerSet)
	}
	if session.UserID != "api_tenant_key:10000:1" {
		t.Fatalf("repaired session owner = %q", session.UserID)
	}
}

func TestGetOrCreateSessionKeepsMatchingOwner(t *testing.T) {
	svc := &ownerSessionService{existing: &types.Session{ID: "conv-bind-4", UserID: "api_tenant_key:10000:1"}}
	h := ownerTestHandler(svc)

	if _, err := h.getOrCreateSession(apiKeyCallerContext(), "conv-bind-4", 10000); err != nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if svc.ownerSet != "" {
		t.Fatalf("SetSessionOwnerID should not run on a matching owner, got %q", svc.ownerSet)
	}
	if svc.created != nil {
		t.Fatal("existing session must not be re-created")
	}
}
