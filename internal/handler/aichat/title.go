package aichat

// 本文件实现 ai_chat 的会话标题自动生成：start 建立会话后，第一条用户消息
// 落库的回合结束时，以该消息为源调用官方会话服务的 GenerateTitle 生成标题。
// 标题一旦存在即不再修改（GenerateTitle 对非空标题直接跳过），因此后续轮次、
// search_context 阶段等其他时机都不会改动标题。

import (
	"context"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// maybeGenerateSessionTitle 在消息回合结束后按需自动生成会话标题。
// 开关 auto_title_enabled 关闭、会话已存在标题、或会话不可用时均不动作；
// 生成失败仅记日志，不影响消息回合本身的结果。
//
// 标题源不直接用本次请求的消息，而是传空 messages 让服务从消息库取第一条
// 用户消息：若本回合用户消息落库失败，不会凭空生成标题；后续轮次触发的
// 补生成也始终以真实的首条用户消息为准。
func (h *AIChatHandler) maybeGenerateSessionTitle(
	ctx context.Context,
	req *AIChatRequest,
	agent *types.CustomAgent,
	tenantID uint64,
) {
	if h.config == nil || h.config.AIChat == nil || !h.config.AIChat.AutoTitleEnabled {
		return
	}
	session, err := h.getOrCreateSession(ctx, req.ConversationID, tenantID)
	if err != nil || session == nil || session.Title != "" {
		return
	}
	modelID := h.resolveModelID(ctx, req, agent)

	// 标题生成是一次额外的模型调用，异步执行以免拖长已结束的流式响应；
	// WithoutCancel 保留租户/语言等上下文值，且不受客户端断开连接影响。
	titleCtx := context.WithoutCancel(ctx)
	go func() {
		if _, err := h.sessionService.GenerateTitle(titleCtx, session, nil, modelID); err != nil {
			logger.Warnf(titleCtx, "AI chat auto title generation failed, session=%s: %v", session.ID, err)
			return
		}
		logger.Infof(titleCtx, "AI chat auto title generated, session=%s", session.ID)
	}()
}
