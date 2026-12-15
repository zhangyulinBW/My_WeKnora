-- Mirrors versioned migration 000145_message_ai_chat_payload:
-- ai_chat 终止事件的结构化载荷随助手消息落库。
-- 本地迁移，编号排在上游之后以避免撞号（上游 000053 为 im_session_mode_indexes）。
-- 注意 ADD COLUMN 不可重复执行：已应用过旧编号 000053 的 SQLite 库需先把
-- schema_migrations.version 置为 59 再启动。

ALTER TABLE messages ADD COLUMN ai_chat_payload TEXT;
