-- +goose Up
-- 00018：user_tokens 按 (username, kind) 查询的专用索引。
--
-- 00012 只有 (user_id, kind) 与 (expires_at) 索引；invite 行 user_id 恒为
-- NULL，以下按 username 过滤的路径全部用不上 (user_id, kind) 前导列：
--   * userColumns 的 invite_pending 派生列（每行用户列表都执行一次子查询）
--   * UnusedInviteToken / PendingInvite（重发邀请与启用/重置的门控）
--   * RevokeUnusedInvites（重发邀请时作废旧链接）
--   * HasInviteFromCreatorIP（登录同 IP 告警，契约 12.5）
-- 本索引与上述 WHERE (kind, username) 同列序；行数少时顺序扫描无感，
-- 用户/token 增长后会明显退化，提前补上。

CREATE INDEX user_tokens_username_kind_idx ON user_tokens (username, kind);

-- +goose Down
DROP INDEX IF EXISTS user_tokens_username_kind_idx;
