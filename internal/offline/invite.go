// invite.go 实现主机侧离线建号 `aiops user invite`（契约 12.5 / 12.3 第
// 25 条）：无 SMTP 的自托管部署此前造不出第二个账号（唯一管理员锁死）。
// 本命令在一个事务里创建与 POST /api/users 相同初始状态的用户行（未启用、
// 待邀请）并签发一次性 invite token，链接只打印到终端、不经投递通道。
package offline

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"aiops/internal/audit"
	"aiops/internal/auth"
	"aiops/internal/store"
)

// usernamePattern 与 HTTP 建号同一字符集（契约 4.1）；emailPattern 同
// httpapi 的基本格式校验；maxEmailLength 是登记邮箱上限（RFC 5321，
// 与 HTTP 同口径）。
var (
	usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	emailPattern    = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
)

const maxEmailLength = 254

// InviteTTLMax 是离线邀请令牌的有效期上限。token 只存 SHA-256 且打印后
// 无法作废（CLI 不回收），不允许签发接近长期凭据的长命邀请。
const InviteTTLMax = 24 * time.Hour

// InviteParams 是 `aiops user invite` 的参数。
type InviteParams struct {
	Username    string
	Email       string
	Role        store.Role
	DisplayName string
	// TTL 是邀请令牌有效期，必填且必须在 (0, InviteTTLMax] 内；<=0 或超限
	// 直接报错（CLI 默认 30 分钟）。
	TTL    time.Duration
	Reason string
}

// InviteResult 是离线建号结果。RawToken 只在这里存在一次，由 CLI 打印后
// 丢弃；数据库只存 SHA-256。Resent=true 表示同名待邀请账号被救回（作废旧
// 邀请后重新签发），CLI 据此区分提示文案。
type InviteResult struct {
	User      store.User
	Token     store.UserToken // 不含明文；ExpiresAt 供打印有效期
	RawToken  string
	ExpiresAt time.Time
	Resent    bool
}

// InviteUser 离线建号：创建停用用户行 + 签发一次性 invite token +
// user.create 审计（同一事务，审计直接追加哈希链并带 host_user/tty）。
//
// 与 POST /api/users 相同的校验口径（用户名/邮箱/角色/展示名）。同名账号
// 若仍是待邀请状态（未启用且仍持有未使用的邀请），作废旧邀请、按本次参数
// 同步 email/role/展示名并重新签发（写 user.invite_resent）——没有 SMTP 的
// 部署邀请过期后唯一管理员救不回该用户名，必须提供与 HTTP 重发同口径的
// 出路；已激活账号仍返回 store.ErrConflict。不依赖投递通道：token 明文经
// 返回值交给 CLI 打印。
func InviteUser(ctx context.Context, st store.Store, authSvc *auth.Service, p InviteParams, now time.Time) (InviteResult, error) {
	if !usernamePattern.MatchString(p.Username) {
		return InviteResult{}, fmt.Errorf("offline: invalid username %q (must match [a-z0-9][a-z0-9._-]{0,63})", p.Username)
	}
	if !emailPattern.MatchString(p.Email) || len(p.Email) > maxEmailLength {
		return InviteResult{}, fmt.Errorf("offline: invalid email %q", p.Email)
	}
	if !p.Role.Valid() {
		return InviteResult{}, fmt.Errorf("offline: invalid role %q (must be admin|operator|approver|auditor)", string(p.Role))
	}
	if utf8.RuneCountInString(p.DisplayName) > 100 {
		return InviteResult{}, errors.New("offline: display name is too long (max 100 runes)")
	}
	if p.TTL <= 0 || p.TTL > InviteTTLMax {
		return InviteResult{}, fmt.Errorf("offline: ttl must be between 1s and %s", InviteTTLMax)
	}
	if strings.TrimSpace(p.Reason) == "" {
		return InviteResult{}, errors.New("offline: reason is required")
	}

	var res InviteResult
	// 建行用随机密码哈希（明文不落任何地方）：与 POST /api/users 相同的
	// 初始状态——未启用，只有兑换邀请链接后才能登录。
	rowPw, _, err := auth.NewSessionToken()
	if err != nil {
		return InviteResult{}, err
	}
	hash, err := auth.HashPassword(rowPw)
	if err != nil {
		return InviteResult{}, err
	}
	err = st.WithTx(ctx, func(tx store.Store) error {
		existing, gerr := tx.Users().ByUsername(ctx, p.Username)
		switch {
		case errors.Is(gerr, store.ErrNotFound):
			u, cerr := tx.Users().Create(ctx, store.CreateUserParams{
				Username:     p.Username,
				PasswordHash: hash,
				Role:         p.Role,
				Enabled:      false,
				DisplayName:  p.DisplayName,
				Email:        p.Email,
			})
			if cerr != nil {
				return cerr
			}
			token, raw, ierr := authSvc.IssueInviteTokenOfflineTx(ctx, tx, u, p.Role, "", "", p.TTL)
			if ierr != nil {
				return ierr
			}
			res = InviteResult{User: u, Token: token, RawToken: raw, ExpiresAt: token.ExpiresAt}
			detail := AuditDetail(p.Reason, "")
			detail["target_user_id"] = u.ID
			detail["username"] = u.Username
			detail["role"] = string(u.Role)
			detail["invite_pending"] = true
			return enqueueAudit(ctx, tx, audit.Event{
				ActorType:    "system",
				ActorID:      "system",
				Action:       "user.create",
				ResourceType: "user",
				ResourceID:   u.ID,
				Detail:       detail,
			}, now)
		case gerr == nil:
			// 同名待邀请账号救回：未启用且仍持有未使用邀请（含已过期），
			// 与 POST /api/users 的「重发邀请」同一判定口径；已激活账号
			// 仍然拒绝（离线救不回一个曾可登录的账号，那属于重置流程）。
			if existing.Enabled {
				return store.ErrConflict
			}
			unused, uerr := tx.Users().UnusedInviteToken(ctx, p.Username)
			if uerr != nil {
				return uerr
			}
			if !unused {
				return store.ErrConflict
			}
			revokedAt := now
			if _, rerr := tx.Users().RevokeUnusedInvites(ctx, p.Username, revokedAt); rerr != nil {
				return rerr
			}
			displayName := existing.DisplayName
			if p.DisplayName != "" {
				displayName = p.DisplayName
			}
			role := p.Role
			email := p.Email
			updated, uerr := tx.Users().Update(ctx, existing.ID, store.UpdateUserParams{
				Role:        &role,
				DisplayName: &displayName,
				Email:       &email,
				UpdatedAt:   revokedAt,
			})
			if uerr != nil {
				return uerr
			}
			token, raw, ierr := authSvc.IssueInviteTokenOfflineTx(ctx, tx, updated, role, "", "", p.TTL)
			if ierr != nil {
				return ierr
			}
			res = InviteResult{User: updated, Token: token, RawToken: raw, ExpiresAt: token.ExpiresAt, Resent: true}
			detail := AuditDetail(p.Reason, "")
			detail["target_user_id"] = updated.ID
			detail["username"] = updated.Username
			detail["role"] = string(updated.Role)
			detail["invite_pending"] = true
			// 救回可以改角色（含改成 admin），与 user.update 对齐记录变更
			// 前后角色——只写新角色无法回答「这个账号原来是什么」；角色
			// 实际没变时不写这两个字段。
			if role != existing.Role {
				detail["from_role"] = string(existing.Role)
				detail["to_role"] = string(role)
			}
			// 审计不落邮箱明文（PII）：只记录本次是否变更了登记邮箱。
			detail["email_changed"] = email != existing.Email
			return enqueueAudit(ctx, tx, audit.Event{
				ActorType:    "system",
				ActorID:      "system",
				Action:       "user.invite_resent",
				ResourceType: "user",
				ResourceID:   updated.ID,
				Detail:       detail,
			}, now)
		default:
			return gerr
		}
	})
	if err != nil {
		return InviteResult{}, err
	}
	return res, nil
}
