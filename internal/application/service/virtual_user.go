package service

// 本文件支撑「API key 调用区分终端用户」：调用方通过 X-External-User-ID 传入
// 终端用户 id（users.id），该用户可能尚未在库中——首次出现时自动建一条虚拟
// 账号（无租户成员关系、不可登录），使会话可以按 users.id 归属与筛选。
// 未传 id 时，会话默认归属系统管理员（最早的活跃系统管理员，回落租户主用户）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"golang.org/x/crypto/bcrypt"
)

var (
	// ErrExternalUserIDInvalid reports an X-External-User-ID value that cannot
	// be a users.id: 1-36 characters of [A-Za-z0-9._-] (the column is
	// varchar(36)). UUIDs are accepted like any other id.
	ErrExternalUserIDInvalid = stderrors.New(
		"external user id must be 1-36 characters of letters, digits, dot, underscore or hyphen",
	)
	// ErrExternalUserTenantMismatch reports an id that already belongs to a
	// different workspace; identities are never re-bound across tenants.
	ErrExternalUserTenantMismatch = stderrors.New("external user id belongs to another workspace")
	// ErrExternalUserInactive reports a disabled account.
	ErrExternalUserInactive = stderrors.New("external user id is disabled")
	// ErrNoAdminUser reports that neither a system admin nor a workspace user
	// could be resolved for default attribution.
	ErrNoAdminUser = stderrors.New("no admin user available for default attribution")
)

// externalUsernamePrefix namespaces auto-created accounts so they can never
// collide with a human-chosen username (which is unique across the platform).
const externalUsernamePrefix = "ext-"

// externalUserIDMaxLen mirrors users.id varchar(36).
const externalUserIDMaxLen = 36

// virtualUserPasswordPlaceholder is hashed into password_hash so the column is
// non-null and logins can never match: the plaintext is random and discarded.
func hashUnusablePassword() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(hex.EncodeToString(buf)), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hashed), nil
}

// normalizeExternalUserID validates a caller-supplied users.id and returns the
// canonical lower-case form.
func normalizeExternalUserID(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || utf8.RuneCountInString(raw) > externalUserIDMaxLen {
		return "", ErrExternalUserIDInvalid
	}
	// Business ids are opaque: accept anything that fits users.id as long as it
	// uses a conservative charset. The colon is deliberately excluded — owner
	// ids of channel scopes look like "api_tenant_key:<tenant>:<key>" and
	// "embed_session:<...>", and an end-user id that mimicked one would be
	// misread by the visibility rules.
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return "", ErrExternalUserIDInvalid
		}
	}
	return raw, nil
}

// EnsureExternalUser resolves the end user identified by a trusted caller.
// The account is created on first use as a virtual user: tenant-scoped, active,
// with an unusable password and no tenant_members row, so it can own
// conversations without gaining console access.
func (s *userService) EnsureExternalUser(
	ctx context.Context, tenantID uint64, userID string,
) (*types.User, error) {
	if tenantID == 0 {
		return nil, stderrors.New("workspace id is required")
	}
	id, err := normalizeExternalUserID(userID)
	if err != nil {
		return nil, err
	}

	if existing, err := s.userRepo.GetUserByID(ctx, id); err == nil && existing != nil {
		if existing.TenantID != tenantID {
			return nil, ErrExternalUserTenantMismatch
		}
		if !existing.IsActive {
			return nil, ErrExternalUserInactive
		}
		return existing, nil
	}

	passwordHash, err := hashUnusablePassword()
	if err != nil {
		return nil, fmt.Errorf("prepare virtual user: %w", err)
	}
	now := time.Now()
	created := &types.User{
		ID:           id,
		Username:     externalUsernamePrefix + id,
		Email:        id + "@external.weknora.local",
		PasswordHash: passwordHash,
		TenantID:     tenantID,
		IsActive:     true,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.userRepo.CreateUser(ctx, created); err != nil {
		// A concurrent request may have created the same identity; re-read and
		// accept it instead of failing the caller.
		if existing, getErr := s.userRepo.GetUserByID(ctx, id); getErr == nil && existing != nil {
			if existing.TenantID != tenantID {
				return nil, ErrExternalUserTenantMismatch
			}
			return existing, nil
		}
		logger.Errorf(ctx, "[aichat] create virtual user %s failed: %v", id, err)
		return nil, fmt.Errorf("create virtual user: %w", err)
	}
	logger.Infof(ctx, "[aichat] created virtual user id=%s tenant=%d", id, tenantID)
	return created, nil
}

// GetAIAdminUser resolves the default owner for API-key conversations that do
// not carry an end-user identity: the earliest-created active system admin
// (the original super admin), falling back to the workspace's primary user.
func (s *userService) GetAIAdminUser(ctx context.Context, tenantID uint64) (*types.User, error) {
	if tenantID == 0 {
		return nil, stderrors.New("workspace id is required")
	}
	admins, _, err := s.userRepo.ListSystemAdmins(ctx, 0, 0)
	if err != nil {
		logger.Warnf(ctx, "[aichat] list system admins failed, falling back to workspace user: %v", err)
	}
	var best *types.User
	for _, admin := range admins {
		if admin == nil || !admin.IsActive || admin.DeletedAt.Valid {
			continue
		}
		if best == nil || admin.CreatedAt.Before(best.CreatedAt) ||
			(admin.CreatedAt.Equal(best.CreatedAt) && admin.ID < best.ID) {
			best = admin
		}
	}
	if best != nil {
		return best, nil
	}
	user, err := s.userRepo.GetUserByTenantID(ctx, tenantID)
	if err != nil || user == nil {
		return nil, ErrNoAdminUser
	}
	return user, nil
}
