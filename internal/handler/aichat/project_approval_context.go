package aichat

// 本文件实现 projectApproval 会话动态字段的同步：approvalTaskIndex 与
// itemData 按「字段出现整体替换、省略沿用、集合 [] 清空」的语义更新，
// 合并后的当前值落库为 role="project_approval_context" 消息（仿 role="start"
// 的持久化方式），跨请求、重启后仍可回读。历史构建器只消费 user/assistant
// 角色，该消息可查询但不污染 LLM 上下文。
//
// 与 processApproval 的 approval_context（approval_context.go）使用独立的
// 角色标识，两种页面类型的会话数据互不串用。

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// projectApprovalContextRole 是会话消息表中项目签审上下文同步消息的角色标识。
const projectApprovalContextRole = "project_approval_context"

// syncProjectApprovalContext 按整体替换语义合并并落库本次请求携带的动态字段：
// 携带的字段覆盖旧值（含 [] 清空），省略的字段沿用最近一次同步值。
// 各字段都未携带时不产生新消息。幂等由消息追加语义保证：读取方总是
// 取最新一条 project_approval_context。
func (h *AIChatHandler) syncProjectApprovalContext(ctx context.Context, session *types.Session, req *AIChatRequest) {
	if session == nil {
		return
	}
	if !rawPayloadPresent(req.ApprovalTaskIndex) && !rawPayloadPresent(req.ItemData) && !rawPayloadPresent(req.AdditionalItems) && !rawPayloadPresent(req.ProjectTaskItemData) {
		return
	}
	merged := mergeApprovalContext(h.loadProjectApprovalContext(ctx, session.ID), req)
	payload, err := json.Marshal(merged)
	if err != nil {
		return
	}
	_, _ = h.messageService.CreateMessage(ctx, &types.Message{
		SessionID:   session.ID,
		Role:        projectApprovalContextRole,
		Content:     string(payload),
		RequestID:   req.RequestID,
		IsCompleted: true,
		CreatedAt:   time.Now(),
	})
}

// loadProjectApprovalContext 返回会话中最近一条 project_approval_context 消息
// 的同步值，从后往前扫描最近 50 条消息；没有同步记录时返回 nil。
func (h *AIChatHandler) loadProjectApprovalContext(ctx context.Context, sessionID string) *approvalContext {
	msgs, err := h.messageService.GetRecentMessagesBySession(ctx, sessionID, 50)
	if err != nil {
		return nil
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m == nil || m.Role != projectApprovalContextRole {
			continue
		}
		var payload approvalContext
		if err := json.Unmarshal([]byte(m.Content), &payload); err != nil {
			continue
		}
		return &payload
	}
	return nil
}
