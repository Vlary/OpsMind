// Package offline 实现主机侧离线恢复子命令（契约 12.3 第 11/25 条 /
// 12.5 / README「单管理员」）：
//
//	aiops admin reset      重置指定用户：生成强随机密码替换 password_hash、
//	                       置 must_change_password=true、吊销其全部 auth
//	                       session 并收敛其待处理授权面、写
//	                       admin.offline_reset 审计；新密码仅打印一次
//	aiops break-glass      一次性批准一条 source=chat 的 pending 审批：置
//	                       approved + break_glass=true、写 admin.break_glass
//	                       审计
//	aiops user invite      离线建号：创建停用用户行并签发一次性邀请令牌
//	                       （不经投递通道，链接打印到终端），写
//	                       user.create 审计；同名待邀请账号作废旧邀请后
//	                       重新签发（救回）
//	aiops sessions revoke-all  删除全部登录会话并写审计（数据库从备份恢复
//	                       后的收敛手段：被停用账号与已吊销会话随库回退）
//
// 这是唯一绕过 HTTP 鉴权的恢复/建号路径，因此只依赖主机文件系统/数据库
// 权限（AIOPS_DATABASE_URL），不监听端口、不经过任何网络身份。审计动作按
// 契约 actor_type=system，detail 含 reason/approval_id?/host_user/tty。
package offline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"strings"
	"time"

	"aiops/internal/audit"
	"aiops/internal/auth"
	"aiops/internal/rbacops"
	"aiops/internal/store"
)

// 审计动作名（契约 9.7）。
const (
	ActionOfflineReset = "admin.offline_reset"
	ActionBreakGlass   = "admin.break_glass"
	// ActionSessionsRevokedAll 是 `aiops sessions revoke-all` 的审计动作。
	ActionSessionsRevokedAll = "sessions.revoked_all"
)

// ErrBreakGlassSource 表示审批来源不支持离线批准：break-glass 只把对话类
// （chat）审批置为已批准——它不执行命令、不落任何执行侧状态，对
// console/batch/policy/terminal 来源的审批放行会让管理员看到「已批准」
// 但什么都没发生。HTTP 审批页是这些来源的唯一批准路径。
var ErrBreakGlassSource = errors.New("offline: break-glass only supports source=chat approvals")

// AuditDetail 返回离线操作的审计 detail（契约 9.7：reason/approval_id?/
// host_user/tty）。
func AuditDetail(reason, approvalID string) map[string]any {
	detail := map[string]any{
		"reason":    reason,
		"host_user": hostUser(),
		"tty":       tty(),
	}
	if approvalID != "" {
		detail["approval_id"] = approvalID
	}
	return detail
}

// ResetAdmin 执行 `aiops admin reset --user <username>`。
//
// 语义：用 crypto/rand 生成强随机密码（与建行同成本 bcrypt 写入
// password_hash）、置 must_change_password=true、吊销全部 auth session、
// 收敛该用户的 pending 审批 / awaiting_approval tool_call / 未消费 grant /
// batch 台，并在同一事务内写 admin.offline_reset 审计。
//
// 旧密码被替换而非仅标记改密：忘记密码时不再依赖旧密码或邮箱可达性
// （初始 admin 账号没有邮箱，HTTP 重置对它恒不可用）。新密码只经返回值
// 交给 CLI 打印一次，数据库/日志/审计都不落明文。
func ResetAdmin(ctx context.Context, st store.Store, username, reason string, now time.Time) (store.User, string, error) {
	if strings.TrimSpace(username) == "" {
		return store.User{}, "", errors.New("offline: username is required")
	}
	u, err := st.Users().ByUsername(ctx, username)
	if err != nil {
		return store.User{}, "", fmt.Errorf("offline: load user %q: %w", username, err)
	}
	// 停用账号的重置是死路：acceptReset 不置 enabled，拿到新密码也登录不了
	//（评审 medium：此前照常「成功」并打印新密码）。与 HTTP 侧重置密码同一
	// 判定口径（errInvitePending）：仍持有未使用邀请（含已过期）的待邀请
	// 账号提示改走邀请流程；曾激活后被停用的账号提示先启用。
	if !u.Enabled {
		unused, uerr := st.Users().UnusedInviteToken(ctx, username)
		if uerr != nil {
			return store.User{}, "", uerr
		}
		if unused {
			return store.User{}, "", fmt.Errorf("account %q is disabled and still has an unused invitation; resend the invitation with `aiops user invite` instead", username)
		}
		return store.User{}, "", fmt.Errorf("account %q is disabled; enable it first (PATCH /api/users), then run admin reset again", username)
	}
	newPassword, err := auth.GenerateResetPassword()
	if err != nil {
		return store.User{}, "", err
	}
	hash, err := auth.HashPassword(newPassword)
	if err != nil {
		return store.User{}, "", err
	}
	detail := AuditDetail(reason, "")
	// 键名避开 password/token 等敏感词（logx.Redact 会把审计 detail 里的
	// 这类键整体打码，true 也看不见）；语义是「凭据已轮换」。
	detail["credential_rotated"] = true
	event := audit.Event{
		ActorType:    "system",
		ActorID:      "system",
		Action:       ActionOfflineReset,
		ResourceType: "user",
		ResourceID:   u.ID,
		Detail:       detail,
	}
	mustChange := true
	err = st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.Users().UpdatePassword(ctx, u.ID, store.UpdatePasswordParams{
			PasswordHash:       hash,
			MustChangePassword: &mustChange,
			UpdatedAt:          now,
		}); err != nil {
			return err
		}
		if err := rbacops.RevokeSessionsAndAuthorizations(ctx, tx, u.ID, now); err != nil {
			return err
		}
		return enqueueAudit(ctx, tx, event, now)
	})
	if err != nil {
		return store.User{}, "", err
	}
	u.MustChangePassword = true
	u.PasswordHash = hash
	return u, newPassword, nil
}

// BreakGlassApprove 执行
// `aiops break-glass --action approve --approval-id <id> --reason <r> --confirm`。
//
// 只允许 --action approve（v1 不做离线拒绝）；审批必须仍为 pending，且
// source=chat——离线批准只改状态不执行命令，对话类审批的执行由会话流在
// 决策后继续，其他来源批准后没有任何后续，明确拒绝（契约 12.3 第 25 条）。
// 批准与 admin.break_glass 审计同事务提交。
func BreakGlassApprove(ctx context.Context, st store.Store, approvalID, reason string, now time.Time) (store.Approval, error) {
	if strings.TrimSpace(approvalID) == "" {
		return store.Approval{}, errors.New("offline: approval id is required")
	}
	if strings.TrimSpace(reason) == "" {
		return store.Approval{}, errors.New("offline: reason is required")
	}
	bg := store.BreakGlassStoreOf(st)
	if bg == nil {
		return store.Approval{}, errors.New("offline: store does not support break-glass")
	}
	var ap store.Approval
	err := st.WithTx(ctx, func(tx store.Store) error {
		txBG := store.BreakGlassStoreOf(tx)
		if txBG == nil {
			return errors.New("offline: transaction does not support break-glass")
		}
		current, gerr := tx.Approvals().Get(ctx, approvalID)
		if gerr != nil {
			return gerr
		}
		// 非 chat 来源（console/batch/policy/terminal）拒绝：这些审批的批准
		// 必须伴随执行侧处理，只有网页审批链路能完成。
		if current.Source != "chat" {
			return fmt.Errorf("%w（source=%s；console/batch/policy/terminal 来源请登录网页在审批页批准）",
				ErrBreakGlassSource, current.Source)
		}
		approved, err := txBG.ApproveBreakGlass(ctx, approvalID, reason, now)
		if err != nil {
			return err
		}
		ap = approved
		return enqueueAudit(ctx, tx, audit.Event{
			ActorType:      "system",
			ActorID:        "system",
			Action:         ActionBreakGlass,
			ResourceType:   "approval",
			ResourceID:     approved.ID,
			ConversationID: approved.ConversationID,
			ServerID:       approved.ServerID,
			Detail:         AuditDetail(reason, approved.ID),
		}, now)
	})
	if err != nil {
		return store.Approval{}, err
	}
	return ap, nil
}

// enqueueAudit 在业务事务内把离线操作审计直接追加到 audit_logs 哈希链
// （audit.AppendOnce）。
//
// 不能用 audit_outbox：离线 CLI 不启动 worker，写 outbox 会让审计在
// audit_logs 里一直缺席——评审实测正是「执行后 audit_logs 计数为 0」。
// 直接追加仍取链锁、读链尾、按库内规范形态复算，链保持连续。
func enqueueAudit(ctx context.Context, tx store.Store, e audit.Event, now time.Time) error {
	return audit.AppendOnce(ctx, tx, e, now)
}

// hostUser 返回执行命令的 OS 用户（审计证据）。
func hostUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

// tty 返回执行命令的终端设备；cron/容器内为空串。
func tty() string {
	for _, fd := range []string{"/dev/stdin", "/dev/tty"} {
		if link, err := os.Readlink(fd); err == nil && link != "" {
			return link
		}
	}
	return ""
}

// NewLogger 返回离线子命令的最小 logger（单行 JSON，便于运维重定向）。
func NewLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
