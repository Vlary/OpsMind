// sessions.go 实现 `aiops sessions revoke-all`（契约 12.3 第 25 条）：数据库
// 从备份恢复后，停用账号与已吊销的会话会随库回退重新有效，且没有任何
// 在线收敛手段（恢复点之后无法逐个 revoke）。本命令一次性删除全部登录
// 会话并写审计，全部用户（含管理员）随后必须重新登录。
package offline

import (
	"context"
	"errors"
	"strings"
	"time"

	"aiops/internal/audit"
	"aiops/internal/store"
)

// sessionRevokeAllStore 是删全部会话的窄接口能力（postgres 的 Sessions()
// 实现）。不进 SessionStore 核心接口——这是一个应极少使用的运维收敛动作，
// 不值得让所有测试 fake 跟着实现。
type sessionRevokeAllStore interface {
	RevokeAllSessions(ctx context.Context) (int64, error)
}

// RevokeAllSessions 删除全部登录会话（含已过期残留）并写
// sessions.revoked_all 审计（同一事务、直接追加哈希链、带 host_user/tty）。
// 返回删除的会话数。reason 必填；存储不支持时返回错误，不部分执行。
func RevokeAllSessions(ctx context.Context, st store.Store, reason string, now time.Time) (int64, error) {
	if strings.TrimSpace(reason) == "" {
		return 0, errors.New("offline: reason is required")
	}
	if _, ok := st.Sessions().(sessionRevokeAllStore); !ok {
		return 0, errors.New("offline: store does not support revoke-all sessions")
	}
	var n int64
	err := st.WithTx(ctx, func(tx store.Store) error {
		probe, ok := tx.Sessions().(sessionRevokeAllStore)
		if !ok {
			return errors.New("offline: transaction does not support revoke-all sessions")
		}
		deleted, derr := probe.RevokeAllSessions(ctx)
		if derr != nil {
			return derr
		}
		n = deleted
		detail := AuditDetail(reason, "")
		detail["sessions_revoked"] = n
		return enqueueAudit(ctx, tx, audit.Event{
			ActorType:    "system",
			ActorID:      "system",
			Action:       ActionSessionsRevokedAll,
			ResourceType: "system",
			Detail:       detail,
		}, now)
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
