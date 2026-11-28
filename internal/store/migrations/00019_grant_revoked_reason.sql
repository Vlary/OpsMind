-- +goose Up
-- 00017 修复：撤销授权断开活动会话要求 ended_reason='grant_revoked'
--（契约 12.6 / OpenAPI DELETE /api/term|rdp/grants/:id 的响应说明均注明
-- 该值），00004 的 CHECK 枚举漏了它——撤销路径的行关闭被 CHECK 拒绝
--（store ErrInvalid，rdpx/termx 只记日志），会话行关不上、撤销断开
-- 静默失效（e2e 实测：撤销后活动 RDP 会话残留，直到客户端自行断开才以
-- client_closed 收尾）。

ALTER TABLE terminal_sessions DROP CONSTRAINT terminal_sessions_ended_reason_check;
ALTER TABLE terminal_sessions
    ADD CONSTRAINT terminal_sessions_ended_reason_check
    CHECK (ended_reason IN
        ('', 'client_closed', 'idle_timeout', 'max_duration',
         'server_shutdown', 'error', 'grant_revoked'));

ALTER TABLE rdp_sessions DROP CONSTRAINT rdp_sessions_ended_reason_check;
ALTER TABLE rdp_sessions
    ADD CONSTRAINT rdp_sessions_ended_reason_check
    CHECK (ended_reason IN
        ('', 'client_closed', 'idle_timeout', 'max_duration',
         'server_shutdown', 'error', 'grant_revoked'));

-- +goose Down
-- 恢复旧枚举前先收敛存量 grant_revoked 行（改 error——撤销断开在旧枚举
-- 下无法表达），否则旧 CHECK 恢复即失败。
UPDATE terminal_sessions SET ended_reason = 'error' WHERE ended_reason = 'grant_revoked';
UPDATE rdp_sessions SET ended_reason = 'error' WHERE ended_reason = 'grant_revoked';

ALTER TABLE rdp_sessions DROP CONSTRAINT rdp_sessions_ended_reason_check;
ALTER TABLE rdp_sessions
    ADD CONSTRAINT rdp_sessions_ended_reason_check
    CHECK (ended_reason IN
        ('', 'client_closed', 'idle_timeout', 'max_duration',
         'server_shutdown', 'error'));

ALTER TABLE terminal_sessions DROP CONSTRAINT terminal_sessions_ended_reason_check;
ALTER TABLE terminal_sessions
    ADD CONSTRAINT terminal_sessions_ended_reason_check
    CHECK (ended_reason IN
        ('', 'client_closed', 'idle_timeout', 'max_duration',
         'server_shutdown', 'error'));
