-- +goose Up
-- 00017：终端/RDP JIT 授权从「单次消费」改为「批准一次、永久可用直到撤销」
-- （产品决策；契约 12.3 第 12 条 / 12.5 / 9.6 同步改写）。
--
-- 此前 grant 批准后 30 分钟内只能开一个会话（ConsumeGrant 以 consumed_at
-- CAS 单次消费）；现在批准后授权持久有效，失效只有两条路：管理员显式撤销
-- （DELETE /api/term|rdp/grants/:id，写 revoked_at/revoked_by，撤销即时
-- 关闭该授权建立的活动会话）或账号收敛（停用/改角色/重置密码，
-- ExpireApprovedGrantsByUser，见 00012）。
--
-- 历史行保持原样：已带 grant_expires_at 的行继续按原有效期过期/被 sweeper
-- 收敛（GrantExpiryStore 只扫 grant_expires_at IS NOT NULL 的行）。其中
-- consumed_at 非空的行是 00017 前早已「消费完」的历史授权（单次消费时代
-- 用掉的），升级时保持原样、不被过期扫描（ExpireStaleGrants）与账号收敛
-- （ExpireApprovedGrantsByUser）改写，也不被「有效授权」查找（ConsumeGrant）
-- 再次命中——它们在旧语义下已经用完了。00017 起新批准的授权
-- grant_expires_at 为 NULL=永久、consumed_at 恒为空，可空 CHECK 放宽见下。
--
--   * approvals_terminal_grant_check 放宽：grant_expires_at 允许 NULL；
--     grant_kind 仍必填（source='terminal' 无法脱离服务器/类型存在）。
--   * approvals 加 revoked_at/revoked_by（可空）：管理员撤销痕迹；status
--     保持 approved（审批事实不变），「有效授权」= approved + revoked_at
--     IS NULL + consumed_at IS NULL + (grant_expires_at IS NULL OR
--     grant_expires_at > now)。撤销形态由 CHECK 约束兜底：撤销只发生在
--     已批准的行上（revoked_at 非空 ⇒ status='approved' 且 revoked_by
--     非空——撤销必须记录执行人）。
--   * rdp_sessions 补 grant_id（对齐 terminal_sessions 00015）：会话与
--     审计必须能回答「本次连接依据哪条授权」。
ALTER TABLE approvals DROP CONSTRAINT IF EXISTS approvals_terminal_grant_check;
ALTER TABLE approvals
    ADD CONSTRAINT approvals_terminal_grant_check
    CHECK (source <> 'terminal' OR grant_kind IS NOT NULL);

ALTER TABLE approvals
    ADD COLUMN revoked_at timestamptz NULL,
    ADD COLUMN revoked_by uuid NULL REFERENCES users (id) ON DELETE SET NULL;

COMMENT ON COLUMN approvals.revoked_at IS
    '管理员撤销时刻（DELETE /api/term|rdp/grants/:id）；NULL=未撤销。00017 起新批准的授权 grant_expires_at=NULL（永久），撤销与账号收敛是仅有的失效方式，撤销即时关闭该授权建立的活动会话。';

ALTER TABLE approvals
    ADD CONSTRAINT approvals_revoked_shape_check
    CHECK (revoked_at IS NULL OR (status = 'approved' AND revoked_by IS NOT NULL));

ALTER TABLE rdp_sessions
    ADD COLUMN grant_id uuid NULL REFERENCES approvals (id) ON DELETE SET NULL;

COMMENT ON COLUMN rdp_sessions.grant_id IS
    '创建会话所依据的 terminal grant（approvals.id）；与 terminal_sessions.grant_id（00015）同语义。NULL=00017 前历史行。';

-- 会话列表的归属过滤补索引（契约 12.3 第 4 条）：List 按
-- user_id = ? AND status = ? 过滤、created_at DESC 排序，此前两张表只有
-- server_id/created_at/status+last_activity_at 索引，无 user_id 开头的
-- 索引，非 auditor 用户翻自己的会话/录制列表是全表扫描过滤——conversations
-- （user_id, last_message_at DESC, id DESC）、诊断/巡检（created_by,
-- created_at DESC）在 00012 都配了同类归属索引，这里对齐。
CREATE INDEX terminal_sessions_user_status_idx
    ON terminal_sessions (user_id, status, created_at DESC, id DESC);
CREATE INDEX rdp_sessions_user_status_idx
    ON rdp_sessions (user_id, status, created_at DESC, id DESC);

-- +goose Down
-- Down 仅限测试/评估；恢复「必须带过期时间」的旧 CHECK 前先回填：
--   * 回填覆盖所有 source='terminal' 且 grant_expires_at 为空的行（不只是
--     status='approved'——00017 之后产生的 pending/denied/expired 行
--     grant_expires_at 同样为 NULL，否则恢复旧 CHECK 必然失败）；时间用
--     coalesce(decided_at, requested_at, now())（pending 行没有 decided_at）。
--   * 已撤销的授权置为 expired：回填 decided_at+30m 之后旧代码没有
--     revoked_at 概念，撤销终态的授权会在旧代码下重新可用——降级时必须
--     保持「已撤销不可用」。
UPDATE approvals
SET grant_expires_at = coalesce(decided_at, requested_at, now()) + interval '30 minutes'
WHERE source = 'terminal' AND grant_expires_at IS NULL;

ALTER TABLE rdp_sessions DROP COLUMN IF EXISTS grant_id;
DROP INDEX IF EXISTS rdp_sessions_user_status_idx;
DROP INDEX IF EXISTS terminal_sessions_user_status_idx;
-- 撤销行改 expired 必须先卸下撤销形态 CHECK（revoked_at 非空 ⇒ approved），
-- 否则「撤销终态 → expired」的降级收敛本身违反约束。
ALTER TABLE approvals DROP CONSTRAINT IF EXISTS approvals_revoked_shape_check;
UPDATE approvals
SET status = 'expired', note = coalesce(nullif(note, ''), 'grant_revoked_downgrade')
WHERE source = 'terminal' AND revoked_at IS NOT NULL;

ALTER TABLE approvals DROP COLUMN IF EXISTS revoked_by;
ALTER TABLE approvals DROP COLUMN IF EXISTS revoked_at;
ALTER TABLE approvals DROP CONSTRAINT IF EXISTS approvals_terminal_grant_check;
ALTER TABLE approvals
    ADD CONSTRAINT approvals_terminal_grant_check
    CHECK (source <> 'terminal' OR (grant_kind IS NOT NULL AND grant_expires_at IS NOT NULL));
