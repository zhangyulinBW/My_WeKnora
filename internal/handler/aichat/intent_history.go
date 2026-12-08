package aichat

// 本文件为意图分类构建最近对话上下文。分类仍以当前用户消息为主：历史只
// 用于消解指代（「刚才那份」「这四份」「继续」）和补全省略，解决省略式
// 追问被单轮分类器判成 normal 的问题。
//
// 会话消息表里混有 start / intent / approval_context 等协议状态消息，它们
// 不是对话内容，注入会干扰分类，因此这里只保留 user / assistant 纯文本。

import (
	"context"
	"strings"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	// intentHistoryFetchLimit 是从消息表拉取的原始消息条数。会话里还有
	// start / intent / approval_context 等内部角色，取 50 条保证能覆盖
	// 最近几轮真实对话。
	intentHistoryFetchLimit = 50
	// intentHistoryMaxMessages 是最多注入的对话消息数（user+assistant
	// 合计）。3 轮足以消解指代，再多会稀释当前消息、增加分类延迟。
	intentHistoryMaxMessages = 6
	// intentHistoryMessageMaxRunes 是单条历史消息的字符上限。
	intentHistoryMessageMaxRunes = 600
	// intentHistoryMaxRunes 是全部历史的字符上限，按「新→旧」顺序填充：
	// 越近的轮次越相关，预算不够时优先保留。
	intentHistoryMaxRunes = 2400
)

// loadIntentHistory 返回用于意图分类的最近对话（按时间升序）。
// 只保留 user / assistant 的非空纯文本；未完成的助手消息（中断轮次）
// 跳过。若当前消息已经落库（同一请求重试），从历史里剔除最近一条相同
// 的用户消息，避免同一句话在提示词里出现两次。
func (h *AIChatHandler) loadIntentHistory(
	ctx context.Context,
	session *types.Session,
	currentMessage string,
) []chat.Message {
	if h == nil || h.messageService == nil || session == nil {
		return nil
	}
	msgs, err := h.messageService.GetRecentMessagesBySession(ctx, session.ID, intentHistoryFetchLimit)
	if err != nil {
		return nil
	}

	current := strings.TrimSpace(currentMessage)
	reversed := make([]chat.Message, 0, intentHistoryMaxMessages)
	totalRunes := 0
	currentUserChecked := false
	for i := len(msgs) - 1; i >= 0 && len(reversed) < intentHistoryMaxMessages; i-- {
		m := msgs[i]
		if m == nil {
			continue
		}
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		// 未完成的助手消息是本轮或中断轮次的半截输出，不进入历史。
		if m.Role == "assistant" && !m.IsCompleted {
			continue
		}
		// 只核对最近一条用户消息：它就是当前请求已落库的副本（重试场景）。
		if m.Role == "user" && !currentUserChecked {
			currentUserChecked = true
			if content == current {
				continue
			}
		}
		content = truncateIntentHistoryText(content, intentHistoryMessageMaxRunes)
		size := len([]rune(content))
		if totalRunes+size > intentHistoryMaxRunes {
			// 更旧的消息相关性更低，预算用完即停止。
			break
		}
		reversed = append(reversed, chat.Message{Role: m.Role, Content: content})
		totalRunes += size
	}

	// 反转为时间升序，让模型按发生顺序阅读。
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	return reversed
}

// formatIntentHistory 把历史消息拼成「用户：/助手：」的纯文本对话。
func formatIntentHistory(history []chat.Message) string {
	if len(history) == 0 {
		return ""
	}
	var b strings.Builder
	for _, m := range history {
		if m.Role == "user" {
			b.WriteString("用户：")
		} else {
			b.WriteString("助手：")
		}
		b.WriteString(m.Content)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// truncateIntentHistoryText 按字符（而非字节）截断，避免切坏中文。
func truncateIntentHistoryText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}
