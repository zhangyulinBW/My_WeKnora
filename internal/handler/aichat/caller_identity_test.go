package aichat

// 本文件测试 /ai/chat 的终端用户身份解析：
//   - API key + X-External-User-ID → 会话归属该 users.id，来源记为 api_direct_header；
//   - API key 不带头 → 归属默认管理员，来源保持 api_tenant_key；
//   - Web 用户 / IM / 嵌入主体原样透传，不被改写；
//   - 非法 id / 跨租户 id 的错误映射到 4xx。

import (
	"context"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type identityUserService struct {
	interfaces.UserService
	ensured     []string
	ensureErr   error
	adminUser   *types.User
	adminErr    error
	adminCalled bool
}

func (s *identityUserService) EnsureExternalUser(
	_ context.Context, _ uint64, userID string,
) (*types.User, error) {
	s.ensured = append(s.ensured, userID)
	if s.ensureErr != nil {
		return nil, s.ensureErr
	}
	return &types.User{ID: userID, TenantID: 10000, IsActive: true}, nil
}

func (s *identityUserService) GetAIAdminUser(_ context.Context, _ uint64) (*types.User, error) {
	s.adminCalled = true
	if s.adminErr != nil {
		return nil, s.adminErr
	}
	if s.adminUser == nil {
		return &types.User{ID: "admin-id", TenantID: 10000}, nil
	}
	return s.adminUser, nil
}

func identityContext(principalType string) context.Context {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(10000))
	if principalType == "" {
		return ctx
	}
	// The auth middleware records the user id alongside the principal; a web
	// session's owner scope is that user id.
	ctx = context.WithValue(ctx, types.UserIDContextKey, "web-user-id")
	return types.WithPrincipal(ctx, types.Principal{Type: principalType, ID: "principal"})
}

func newIdentityRequest(header string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/ai/chat", nil)
	if header != "" {
		c.Request.Header.Set(CallerIdentityHeader, header)
	}
	return c
}

func TestApplyCallerIdentityUsesHeaderUser(t *testing.T) {
	users := &identityUserService{}
	h := &AIChatHandler{userService: users}
	c := newIdentityRequest("a108f8b2-7ac8-492e-a455-996c74238b63")

	ctx, err := h.applyCallerIdentity(c, identityContext(types.PrincipalAPITenant), 10000)
	if err != nil {
		t.Fatalf("applyCallerIdentity: %v", err)
	}
	if got := types.SessionOwnerIDFromContext(ctx); got != "a108f8b2-7ac8-492e-a455-996c74238b63" {
		t.Fatalf("owner = %q, want the header user", got)
	}
	if got := types.PrincipalAuthSourceFromContext(ctx); got != types.AuthSourceAPIDirectHeader {
		t.Fatalf("auth source = %q, want %q", got, types.AuthSourceAPIDirectHeader)
	}
	if users.adminCalled {
		t.Fatal("admin fallback must not run when an identity header is present")
	}
}

func TestApplyCallerIdentityFallsBackToAdmin(t *testing.T) {
	users := &identityUserService{adminUser: &types.User{ID: "admin-uuid", TenantID: 10000}}
	h := &AIChatHandler{userService: users}
	c := newIdentityRequest("")

	ctx, err := h.applyCallerIdentity(c, identityContext(types.PrincipalAPITenant), 10000)
	if err != nil {
		t.Fatalf("applyCallerIdentity: %v", err)
	}
	if got := types.SessionOwnerIDFromContext(ctx); got != "admin-uuid" {
		t.Fatalf("owner = %q, want the default admin", got)
	}
	if got := types.PrincipalAuthSourceFromContext(ctx); got != types.AuthSourceAPITenantKey {
		t.Fatalf("auth source = %q, want %q", got, types.AuthSourceAPITenantKey)
	}
}

func TestApplyCallerIdentityLeavesWebUserUntouched(t *testing.T) {
	users := &identityUserService{}
	h := &AIChatHandler{userService: users}
	c := newIdentityRequest("a108f8b2-7ac8-492e-a455-996c74238b63")

	ctx, err := h.applyCallerIdentity(c, identityContext(types.PrincipalWebUser), 10000)
	if err != nil {
		t.Fatalf("applyCallerIdentity: %v", err)
	}
	if got := types.SessionOwnerIDFromContext(ctx); got != "web-user-id" {
		t.Fatalf("owner = %q, want the web user's own scope", got)
	}
	if len(users.ensured) != 0 || users.adminCalled {
		t.Fatal("web users must not trigger identity provisioning")
	}
}

func TestApplyCallerIdentityLeavesChannelPrincipalsUntouched(t *testing.T) {
	for _, principalType := range []string{types.PrincipalIMUser, types.PrincipalEmbedSession} {
		users := &identityUserService{}
		h := &AIChatHandler{userService: users}
		ctx, err := h.applyCallerIdentity(newIdentityRequest(""), identityContext(principalType), 10000)
		if err != nil {
			t.Fatalf("%s: applyCallerIdentity: %v", principalType, err)
		}
		if _, ok := types.SessionOwnerUserIDFromContext(ctx); ok {
			t.Fatalf("%s: channel principal must keep its own scope", principalType)
		}
	}
}

func TestIdentityErrorStatus(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{service.ErrExternalUserIDInvalid, http.StatusBadRequest},
		{service.ErrExternalUserTenantMismatch, http.StatusForbidden},
		{service.ErrExternalUserInactive, http.StatusForbidden},
		{service.ErrNoAdminUser, http.StatusInternalServerError},
		{stderrors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if got := identityErrorStatus(tc.err); got != tc.want {
			t.Fatalf("identityErrorStatus(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}
