package middleware

// 本文件测试会话类接口的终端用户身份解析（X-External-User-ID）：
//   - 带上就按该 users.id 归属，未带上归属默认管理员；
//   - 只在聊天/会话/消息路由生效，其它 API 保持原归属；
//   - 租户启用旧的 external principal 模式时不介入；
//   - 非法 id / 跨租户 id 分别映射 400 / 403 并中断请求。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

type chatIdentityUserService struct {
	interfaces.UserService
	ensured    []string
	ensureErr  error
	adminID    string
	adminErr   error
	adminCalls int
}

func (s *chatIdentityUserService) EnsureExternalUser(
	_ context.Context, _ uint64, userID string,
) (*types.User, error) {
	s.ensured = append(s.ensured, userID)
	if s.ensureErr != nil {
		return nil, s.ensureErr
	}
	return &types.User{ID: userID, TenantID: 10000, IsActive: true}, nil
}

func (s *chatIdentityUserService) GetAIAdminUser(_ context.Context, _ uint64) (*types.User, error) {
	s.adminCalls++
	if s.adminErr != nil {
		return nil, s.adminErr
	}
	id := s.adminID
	if id == "" {
		id = "admin-id"
	}
	return &types.User{ID: id, TenantID: 10000}, nil
}

func newChatIdentityContext(header string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	if header != "" {
		c.Request.Header.Set(defaultExternalUserIDHeader, header)
	}
	return c, w
}

func TestChatSessionIdentityPath(t *testing.T) {
	yes := []string{"/api/v1/ai/chat", "/api/v1/sessions", "/api/v1/sessions/:id/messages", "/api/v1/messages/:id/load"}
	for _, p := range yes {
		if !chatSessionIdentityPath(p) {
			t.Fatalf("%q should resolve a chat identity", p)
		}
	}
	no := []string{"", "/api/v1/knowledge-bases", "/api/v1/tenants/1/api-keys", "/api/v1/agents"}
	for _, p := range no {
		if chatSessionIdentityPath(p) {
			t.Fatalf("%q must keep its existing attribution", p)
		}
	}
}

func TestUsesLegacyExternalPrincipal(t *testing.T) {
	if usesLegacyExternalPrincipal(nil) {
		t.Fatal("nil tenant must not opt into legacy mode")
	}
	if usesLegacyExternalPrincipal(&types.Tenant{}) {
		t.Fatal("unconfigured tenant must not opt into legacy mode")
	}
	for _, mode := range []types.APIPrincipalMode{types.APIPrincipalModeDirect, types.APIPrincipalModeSignedToken} {
		tenant := &types.Tenant{APIPrincipalConfig: &types.APIPrincipalConfig{Mode: mode}}
		if !usesLegacyExternalPrincipal(tenant) {
			t.Fatalf("mode %q should keep legacy scoping", mode)
		}
	}
	tenant := &types.Tenant{APIPrincipalConfig: &types.APIPrincipalConfig{Mode: types.APIPrincipalModeTenant}}
	if usesLegacyExternalPrincipal(tenant) {
		t.Fatal("tenant-principal mode should use the end-user identity")
	}
}

func TestApplyChatSessionIdentityUsesHeaderUser(t *testing.T) {
	users := &chatIdentityUserService{}
	c, _ := newChatIdentityContext("demo-user-0001")

	applyChatSessionIdentity(c, users, 10000)

	if got, _ := types.SessionOwnerUserIDFromContext(c.Request.Context()); got != "demo-user-0001" {
		t.Fatalf("owner = %q, want the header user", got)
	}
	if got := types.PrincipalAuthSourceFromContext(c.Request.Context()); got != types.AuthSourceAPIDirectHeader {
		t.Fatalf("auth source = %q", got)
	}
	if users.adminCalls != 0 {
		t.Fatal("admin fallback must not run when the header is present")
	}
}

func TestApplyChatSessionIdentityFallsBackToAdmin(t *testing.T) {
	users := &chatIdentityUserService{adminID: "admin-uuid"}
	c, _ := newChatIdentityContext("")

	applyChatSessionIdentity(c, users, 10000)

	if got, _ := types.SessionOwnerUserIDFromContext(c.Request.Context()); got != "admin-uuid" {
		t.Fatalf("owner = %q, want the default admin", got)
	}
	if len(users.ensured) != 0 {
		t.Fatal("no header must not provision a user")
	}
}

func TestApplyChatSessionIdentityErrorStatuses(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{service.ErrExternalUserIDInvalid, http.StatusBadRequest},
		{service.ErrExternalUserTenantMismatch, http.StatusForbidden},
		{service.ErrExternalUserInactive, http.StatusForbidden},
	}
	for _, tc := range cases {
		users := &chatIdentityUserService{ensureErr: tc.err}
		c, w := newChatIdentityContext("bad-id")
		applyChatSessionIdentity(c, users, 10000)
		if w.Code != tc.want {
			t.Fatalf("err %v mapped to %d, want %d", tc.err, w.Code, tc.want)
		}
		if !c.IsAborted() {
			t.Fatalf("err %v must abort the request", tc.err)
		}
		if _, ok := types.SessionOwnerUserIDFromContext(c.Request.Context()); ok {
			t.Fatal("a rejected identity must not set an owner override")
		}
	}
}
