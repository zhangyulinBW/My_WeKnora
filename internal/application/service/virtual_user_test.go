package service

// 本文件测试「API key 调用区分终端用户」的身份解析：
//   - 外部 id 必须是 users.id 形式的规范 UUID；
//   - 首次出现自动创建租户内虚拟账号（无成员关系、不可登录），并发/重复调用幂等；
//   - 跨租户 id、停用账号一律拒绝；
//   - 未携带身份时回落最早的活跃系统管理员，其次租户主用户。

import (
	"context"
	stderrors "errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type stubUserRepo struct {
	interfaces.UserRepository
	byID       map[string]*types.User
	createErr  error
	created    []*types.User
	admins     []*types.User
	tenantUser *types.User
}

func (s *stubUserRepo) GetUserByID(_ context.Context, id string) (*types.User, error) {
	if u, ok := s.byID[id]; ok {
		return u, nil
	}
	return nil, stderrors.New("record not found")
}

func (s *stubUserRepo) CreateUser(_ context.Context, u *types.User) error {
	if s.createErr != nil {
		return s.createErr
	}
	s.created = append(s.created, u)
	if s.byID == nil {
		s.byID = map[string]*types.User{}
	}
	s.byID[u.ID] = u
	return nil
}

func (s *stubUserRepo) ListSystemAdmins(_ context.Context, _, _ int) ([]*types.User, int64, error) {
	return s.admins, int64(len(s.admins)), nil
}

func (s *stubUserRepo) GetUserByTenantID(_ context.Context, _ uint64) (*types.User, error) {
	if s.tenantUser == nil {
		return nil, stderrors.New("record not found")
	}
	return s.tenantUser, nil
}

func newVirtualUserTestService(repo *stubUserRepo) *userService {
	return &userService{userRepo: repo}
}

const testExternalID = "a108f8b2-7ac8-492e-a455-996c74238b63"

func TestEnsureExternalUserCreatesVirtualAccount(t *testing.T) {
	repo := &stubUserRepo{}
	svc := newVirtualUserTestService(repo)

	user, err := svc.EnsureExternalUser(context.Background(), 10000, testExternalID)
	if err != nil {
		t.Fatalf("EnsureExternalUser: %v", err)
	}
	if user.ID != testExternalID || user.TenantID != 10000 {
		t.Fatalf("created user = %+v", user)
	}
	if len(repo.created) != 1 {
		t.Fatalf("created rows = %d, want 1", len(repo.created))
	}
	if user.PasswordHash == "" {
		t.Fatal("virtual account must carry an unusable password hash, not an empty one")
	}
	if user.IsSystemAdmin || user.CanAccessAllTenants {
		t.Fatal("virtual account must not carry privileges")
	}
}

func TestEnsureExternalUserIsIdempotent(t *testing.T) {
	repo := &stubUserRepo{byID: map[string]*types.User{
		testExternalID: {ID: testExternalID, TenantID: 10000, IsActive: true},
	}}
	svc := newVirtualUserTestService(repo)

	if _, err := svc.EnsureExternalUser(context.Background(), 10000, testExternalID); err != nil {
		t.Fatalf("EnsureExternalUser: %v", err)
	}
	if len(repo.created) != 0 {
		t.Fatalf("existing identity must not be re-created, got %d inserts", len(repo.created))
	}
}

func TestEnsureExternalUserRejectsOtherTenant(t *testing.T) {
	repo := &stubUserRepo{byID: map[string]*types.User{
		testExternalID: {ID: testExternalID, TenantID: 10002, IsActive: true},
	}}
	svc := newVirtualUserTestService(repo)

	_, err := svc.EnsureExternalUser(context.Background(), 10000, testExternalID)
	if !stderrors.Is(err, ErrExternalUserTenantMismatch) {
		t.Fatalf("err = %v, want tenant mismatch", err)
	}
}

func TestEnsureExternalUserRejectsInactive(t *testing.T) {
	repo := &stubUserRepo{byID: map[string]*types.User{
		testExternalID: {ID: testExternalID, TenantID: 10000, IsActive: false},
	}}
	svc := newVirtualUserTestService(repo)

	_, err := svc.EnsureExternalUser(context.Background(), 10000, testExternalID)
	if !stderrors.Is(err, ErrExternalUserInactive) {
		t.Fatalf("err = %v, want inactive", err)
	}
}

func TestEnsureExternalUserValidatesIDShape(t *testing.T) {
	svc := newVirtualUserTestService(&stubUserRepo{})
	for _, bad := range []string{
		"",
		strings.Repeat("a", 37),
		"has space",
		"api_tenant_key:10000:1", // colon would mimic a channel scope
		"用户一",
		"{a108f8b2-7ac8-492e-a455-996c74238b63}",
	} {
		if _, err := svc.EnsureExternalUser(context.Background(), 10000, bad); !stderrors.Is(err, ErrExternalUserIDInvalid) {
			t.Fatalf("id %q: err = %v, want invalid", bad, err)
		}
	}
	// Any business id within users.id's 36 chars is accepted, UUID or not.
	for _, good := range []string{"not-a-uuid", "user-0001", "zhang.san_01", testExternalID, strings.Repeat("a", 36)} {
		if _, err := svc.EnsureExternalUser(context.Background(), 10000, good); err != nil {
			t.Fatalf("id %q: err = %v, want accepted", good, err)
		}
	}
}

func TestGetAIAdminUserPicksEarliestActiveSystemAdmin(t *testing.T) {
	earlier := time.Now().Add(-48 * time.Hour)
	later := time.Now().Add(-time.Hour)
	repo := &stubUserRepo{
		admins: []*types.User{
			{ID: "admin-new", IsSystemAdmin: true, IsActive: true, CreatedAt: later},
			{ID: "admin-old", IsSystemAdmin: true, IsActive: true, CreatedAt: earlier},
			{ID: "admin-disabled", IsSystemAdmin: true, IsActive: false, CreatedAt: earlier.Add(-time.Hour)},
		},
	}
	svc := newVirtualUserTestService(repo)

	user, err := svc.GetAIAdminUser(context.Background(), 10000)
	if err != nil {
		t.Fatalf("GetAIAdminUser: %v", err)
	}
	if user.ID != "admin-old" {
		t.Fatalf("picked %q, want the earliest active system admin", user.ID)
	}
}

func TestGetAIAdminUserFallsBackToTenantUser(t *testing.T) {
	repo := &stubUserRepo{tenantUser: &types.User{ID: "tenant-owner", TenantID: 10000, IsActive: true}}
	svc := newVirtualUserTestService(repo)

	user, err := svc.GetAIAdminUser(context.Background(), 10000)
	if err != nil || user == nil || user.ID != "tenant-owner" {
		t.Fatalf("user=%v err=%v, want the workspace primary user", user, err)
	}
}

func TestGetAIAdminUserFailsWithoutAnyCandidate(t *testing.T) {
	svc := newVirtualUserTestService(&stubUserRepo{})

	if _, err := svc.GetAIAdminUser(context.Background(), 10000); !stderrors.Is(err, ErrNoAdminUser) {
		t.Fatalf("err = %v, want ErrNoAdminUser", err)
	}
}
