package aichat

// 本文件解析 /ai/chat 的终端用户身份：API key 调用方可通过 X-External-User-ID
// 指定会话归属的用户（users.id），未指定时归属默认系统管理员。
//
// 设计要点：
//   - 只改会话归属（sessions.user_id），不改鉴权主体。API key 的租户/能力判定
//     仍由中间件与 APIKeyGate 完成，这里只回答"这段对话属于谁"。
//   - 用户可能尚未入库：首次出现时创建租户内的虚拟账号（无成员关系、不可登录），
//     使会话可以按 users.id 归属、筛选与回放。
//   - Web 用户与渠道主体（IM / 嵌入 / MCP）已有自己的身份，原样透传。

import (
	"context"
	stderrors "errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
)

// CallerIdentityHeader 是 /ai/chat 的终端用户身份头，值为 users.id（UUID）。
const CallerIdentityHeader = "X-External-User-ID"

// applyCallerIdentity 在已鉴权的请求上下文上叠加会话归属身份。
// 返回的 ctx 供后续会话/消息读写使用；错误映射见 identityErrorStatus。
func (h *AIChatHandler) applyCallerIdentity(
	c *gin.Context, ctx context.Context, tenantID uint64,
) (context.Context, error) {
	if h.userService == nil {
		return ctx, nil
	}
	// The auth middleware resolves the same identity for API-key requests on
	// chat surfaces; only fall back when it has not (non-API-key paths, or a
	// tenant whose legacy external-principal mode applies).
	if _, ok := types.SessionOwnerUserIDFromContext(ctx); ok {
		return ctx, nil
	}
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok {
		return ctx, nil
	}
	switch principal.Type {
	case types.PrincipalAPITenant:
		// 普通 API key：允许指定终端用户，缺省归管理员。带租户级外部主体
		// 配置（direct_header / signed_token）的调用方保持其既有主体作用域，
		// 避免同一调用方在 /ai/chat 与会话接口之间归属分裂。
	default:
		return ctx, nil
	}

	if externalUserID := strings.TrimSpace(c.GetHeader(CallerIdentityHeader)); externalUserID != "" {
		user, err := h.userService.EnsureExternalUser(ctx, tenantID, externalUserID)
		if err != nil {
			return ctx, err
		}
		ctx = types.WithSessionOwnerUserID(ctx, user.ID)
		ctx = types.WithPrincipalAuthSource(ctx, types.AuthSourceAPIDirectHeader)
		return ctx, nil
	}

	admin, err := h.userService.GetAIAdminUser(ctx, tenantID)
	if err != nil {
		return ctx, err
	}
	ctx = types.WithSessionOwnerUserID(ctx, admin.ID)
	// 未携带身份时沿用鉴权来源（通常是 api_tenant_key），只在缺失时补默认值，
	// 以免覆盖平台 key / 签名 token 的真实来源。
	if types.PrincipalAuthSourceFromContext(ctx) == "" {
		ctx = types.WithPrincipalAuthSource(ctx, types.AuthSourceAPITenantKey)
	}
	return ctx, nil
}

// identityErrorStatus 把身份解析错误映射为 HTTP 状态码。
func identityErrorStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case stderrors.Is(err, service.ErrExternalUserIDInvalid):
		return http.StatusBadRequest
	case stderrors.Is(err, service.ErrExternalUserTenantMismatch),
		stderrors.Is(err, service.ErrExternalUserInactive):
		return http.StatusForbidden
	default:
		return http.StatusInternalServerError
	}
}
