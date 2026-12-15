-- ai_chat 终止事件的结构化载荷（search_draft / approval_draft /
-- approval_task_selection）：随助手消息落库，供官方历史接口
-- GET /messages/{session_id}/load 回放结构化卡片。
-- 该列不进入 LLM 上下文（历史构建器只读 Content）。
-- 本地迁移，编号排在上游之后以避免撞号（上游 000137 为 im_session_mode_indexes）；
-- IF NOT EXISTS 保证已应用过旧编号 000137 的库重跑安全。

ALTER TABLE messages ADD COLUMN IF NOT EXISTS ai_chat_payload JSONB;
