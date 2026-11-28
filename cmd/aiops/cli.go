// cli.go 是主机侧离线恢复/建号子命令的解析与装配（契约 12.3 第 11/25 条）。
//
// 子命令在启动任何监听之前判定：命中即执行并返回，绝不进入服务主循环。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"aiops/internal/auth"
	"aiops/internal/config"
	"aiops/internal/logx"
	"aiops/internal/offline"
	"aiops/internal/store"
	"aiops/internal/store/postgres"
)

// offlineUsage 是子命令帮助文本。
const offlineUsage = `用法：
  aiops admin reset --user <username> --reason <text> [--confirm]
  aiops break-glass --action approve --approval-id <uuid> --reason <text> --confirm
  aiops user invite --username <u> --email <addr> --role <admin|operator|approver|auditor>
                    [--display-name <n>] [--ttl 30m] --reason <text> --confirm
  aiops sessions revoke-all --reason <text> --confirm

主机侧离线恢复/建号（需文件系统/数据库权限；不经过 HTTP、不监听端口）：
  admin reset         生成新的强随机密码替换旧哈希、置 must_change_password=true、
                      吊销全部会话并作废该用户待处理审批/未消费终端授权，
                      写 admin.offline_reset 审计；新密码仅打印一次。
                      已停用或仍在等待邀请的账号会被拒绝。
  break-glass         一次性批准一条 source=chat 的 pending 审批（其他来源
                      请走网页审批），写 admin.break_glass 审计。
  user invite         离线建号（不依赖 SMTP）：创建未启用用户行并签发一次性
                      邀请令牌，邀请链接打印到终端，写 user.create 审计；
                      同名待邀请账号会作废旧邀请后重新签发（救回）。
  sessions revoke-all 删除全部登录会话并写 sessions.revoked_all 审计（数据库
                      从备份恢复后的会话收敛手段，全部用户需重新登录）。
                      注意：回退变回启用的账号其原密码仍然有效——恢复备份后
                      还需另行核对账号启停状态、作废未使用的邀请与重置令牌。
`

// offlineCommand 是解析后的子命令。
type offlineCommand struct {
	kind       string // admin-reset | break-glass | user-invite | sessions-revoke-all
	username   string
	approvalID string
	reason     string
	confirm    bool
	// 以下仅 user-invite：建号参数与邀请令牌有效期。
	email       string
	role        store.Role
	displayName string
	ttl         time.Duration
	// out 是 audit anchor 的输出文件路径（仅 audit-anchor）。
	out string
}

// parseOfflineCommand 解析 argv（不含程序名）。非离线子命令返回 nil, nil，
// 由调用方进入正常服务启动。
//
// 任何 --help 也返回 nil,nil 之外的用法错误（退出码 2），避免把拼错参数
// 静默当成「启动服务」——这正是评审 high：break-glass 曾直接起了一个服务进程。
func parseOfflineCommand(argv []string) (*offlineCommand, error) {
	if len(argv) < 2 {
		// 只敲组名（aiops admin / user / sessions）不带子命令时必须拒绝，
		// 不能静默落进正常服务启动——再起一个监听进程正是评审 high 的本意
		// 要防的事故形态。
		switch {
		case len(argv) == 1 && argv[0] == "admin":
			return nil, errors.New("admin: missing subcommand (only reset is supported)")
		case len(argv) == 1 && argv[0] == "user":
			return nil, errors.New("user: missing subcommand (only invite is supported)")
		case len(argv) == 1 && argv[0] == "sessions":
			return nil, errors.New("sessions: missing subcommand (only revoke-all is supported)")
		case len(argv) == 1 && argv[0] == "audit":
			return nil, errors.New("audit: missing subcommand (only anchor is supported)")
		}
		return nil, nil
	}
	switch argv[0] {
	case "admin":
		if argv[1] != "reset" {
			return nil, fmt.Errorf("unknown admin subcommand %q", argv[1])
		}
		fs := flag.NewFlagSet("admin reset", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		username := fs.String("user", "", "target username")
		reason := fs.String("reason", "", "audit reason")
		confirm := fs.Bool("confirm", false, "required to apply")
		if err := fs.Parse(argv[2:]); err != nil {
			return nil, fmt.Errorf("admin reset: %w", err)
		}
		if fs.NArg() > 0 {
			return nil, fmt.Errorf("admin reset: unexpected arguments %v", fs.Args())
		}
		if strings.TrimSpace(*username) == "" {
			return nil, errors.New("admin reset: --user is required")
		}
		if strings.TrimSpace(*reason) == "" {
			return nil, errors.New("admin reset: --reason is required")
		}
		return &offlineCommand{kind: "admin-reset", username: *username, reason: *reason, confirm: *confirm}, nil
	case "audit":
		if argv[1] != "anchor" {
			return nil, fmt.Errorf("unknown audit subcommand %q", argv[1])
		}
		fs := flag.NewFlagSet("audit anchor", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		out := fs.String("out", "", "anchor output file (append-only JSON lines)")
		if err := fs.Parse(argv[2:]); err != nil {
			return nil, fmt.Errorf("audit anchor: %w", err)
		}
		if fs.NArg() > 0 {
			return nil, fmt.Errorf("audit anchor: unexpected arguments %v", fs.Args())
		}
		if strings.TrimSpace(*out) == "" {
			return nil, errors.New("audit anchor: --out is required")
		}
		return &offlineCommand{kind: "audit-anchor", out: *out}, nil
	case "break-glass":
		fs := flag.NewFlagSet("break-glass", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		action := fs.String("action", "approve", "only approve is supported")
		approvalID := fs.String("approval-id", "", "pending approval id")
		reason := fs.String("reason", "", "audit reason")
		confirm := fs.Bool("confirm", false, "required to apply")
		if err := fs.Parse(argv[1:]); err != nil {
			return nil, fmt.Errorf("break-glass: %w", err)
		}
		if fs.NArg() > 0 {
			return nil, fmt.Errorf("break-glass: unexpected arguments %v", fs.Args())
		}
		if *action != "approve" {
			return nil, fmt.Errorf("break-glass: unsupported action %q (only approve)", *action)
		}
		if strings.TrimSpace(*approvalID) == "" {
			return nil, errors.New("break-glass: --approval-id is required")
		}
		if strings.TrimSpace(*reason) == "" {
			return nil, errors.New("break-glass: --reason is required")
		}
		return &offlineCommand{kind: "break-glass", approvalID: *approvalID, reason: *reason, confirm: *confirm}, nil
	case "user":
		if argv[1] != "invite" {
			return nil, fmt.Errorf("unknown user subcommand %q", argv[1])
		}
		fs := flag.NewFlagSet("user invite", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		username := fs.String("username", "", "target username")
		email := fs.String("email", "", "account email (invite links require it)")
		role := fs.String("role", "", "admin|operator|approver|auditor")
		displayName := fs.String("display-name", "", "display name")
		ttl := fs.Duration("ttl", 30*time.Minute, "invite token ttl (max 24h)")
		reason := fs.String("reason", "", "audit reason")
		confirm := fs.Bool("confirm", false, "required to apply")
		if err := fs.Parse(argv[2:]); err != nil {
			return nil, fmt.Errorf("user invite: %w", err)
		}
		if fs.NArg() > 0 {
			return nil, fmt.Errorf("user invite: unexpected arguments %v", fs.Args())
		}
		if strings.TrimSpace(*username) == "" {
			return nil, errors.New("user invite: --username is required")
		}
		if strings.TrimSpace(*email) == "" {
			return nil, errors.New("user invite: --email is required")
		}
		if strings.TrimSpace(*role) == "" {
			return nil, errors.New("user invite: --role is required")
		}
		if strings.TrimSpace(*reason) == "" {
			return nil, errors.New("user invite: --reason is required")
		}
		return &offlineCommand{
			kind:        "user-invite",
			username:    *username,
			email:       *email,
			role:        store.Role(*role),
			displayName: *displayName,
			ttl:         *ttl,
			reason:      *reason,
			confirm:     *confirm,
		}, nil
	case "sessions":
		if argv[1] != "revoke-all" {
			return nil, fmt.Errorf("unknown sessions subcommand %q (only revoke-all)", argv[1])
		}
		fs := flag.NewFlagSet("sessions revoke-all", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		reason := fs.String("reason", "", "audit reason")
		confirm := fs.Bool("confirm", false, "required to apply")
		if err := fs.Parse(argv[2:]); err != nil {
			return nil, fmt.Errorf("sessions revoke-all: %w", err)
		}
		if fs.NArg() > 0 {
			return nil, fmt.Errorf("sessions revoke-all: unexpected arguments %v", fs.Args())
		}
		if strings.TrimSpace(*reason) == "" {
			return nil, errors.New("sessions revoke-all: --reason is required")
		}
		return &offlineCommand{kind: "sessions-revoke-all", reason: *reason, confirm: *confirm}, nil
	default:
		return nil, fmt.Errorf("unknown subcommand %q", argv[0])
	}
}

// runOfflineCommand 执行离线子命令并返回进程退出码（0 成功 / 1 失败 / 2 用法）。
func runOfflineCommand(cmd *offlineCommand, argv []string, stdout io.Writer) int {
	if cmd == nil {
		return 0
	}
	// 先校验 kind 与 --confirm，再加载配置/连库：参数错误不应触发任何
	// 外部副作用（也不该因配置缺失而报成 1）。
	switch cmd.kind {
	case "admin-reset", "break-glass", "user-invite", "sessions-revoke-all", "audit-anchor":
	default:
		fmt.Fprintf(stdout, "未知子命令 %q\n", cmd.kind)
		return 2
	}
	if cmd.kind == "audit-anchor" {
		return runAnchorCommand(cmd.out, "", stdout)
	}
	if !cmd.confirm {
		fmt.Fprint(stdout, offlineUsage)
		fmt.Fprintln(stdout, "\n拒绝执行：缺少 --confirm（离线恢复/建号会改变安全状态）。")
		return 2
	}
	// user-invite 的取值校验放在这里（而不是 flag 解析）：给出中文说明的
	// 非零退出码，且不触发任何数据库访问。
	if cmd.kind == "user-invite" {
		if !cmd.role.Valid() {
			fmt.Fprintf(stdout, "user invite：--role 必须是 admin|operator|approver|auditor 之一（当前为 %q）。\n", string(cmd.role))
			return 2
		}
		if cmd.ttl <= 0 || cmd.ttl > offline.InviteTTLMax {
			fmt.Fprintf(stdout, "user invite：--ttl 必须在 1s 到 %s 之间（当前为 %s）。\n", offline.InviteTTLMax, cmd.ttl)
			return 2
		}
	}
	// sessions revoke-all：reason 在 flag 解析层已必填，这里兜住直接构造的
	// 调用（空白串），同样不触发任何数据库访问。
	if cmd.kind == "sessions-revoke-all" && strings.TrimSpace(cmd.reason) == "" {
		fmt.Fprintln(stdout, "sessions revoke-all：必须指定 --reason <text>（审计需要说明收敛原因）。")
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stdout, "配置错误：%v\n", err)
		return 1
	}
	log := logx.New(cfg.LogLevel)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := postgres.Open(ctx, cfg.DatabaseURL, log)
	if err != nil {
		fmt.Fprintf(stdout, "数据库不可用：%v\n", err)
		return 1
	}
	defer st.Close()

	now := time.Now().UTC()
	switch cmd.kind {
	case "admin-reset":
		u, newPassword, err := offline.ResetAdmin(ctx, st, cmd.username, cmd.reason, now)
		if err != nil {
			fmt.Fprintf(stdout, "admin reset 失败：%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "已重置 %s（id=%s）：已生成新的随机密码写入账号，must_change_password=true，全部会话与待处理授权已作废。\n",
			u.Username, u.ID)
		fmt.Fprintln(stdout, "新登录密码（仅显示这一次，请立即登录并修改）：")
		fmt.Fprintln(stdout, newPassword)
		// 会话吊销只删 auth session 行：已建立的终端/远程桌面连接由 30 秒
		// 复检兜底断开（契约 12.3 第 13 条），提示运维不要依赖旧连接。
		fmt.Fprintln(stdout, "提示：该账号已建立的终端与远程桌面连接最多 30 秒后断开。")
		return 0
	case "user-invite":
		authSvc := auth.NewService(st, auth.Config{Clock: func() time.Time { return now }})
		res, err := offline.InviteUser(ctx, st, authSvc, offline.InviteParams{
			Username:    cmd.username,
			Email:       cmd.email,
			Role:        cmd.role,
			DisplayName: cmd.displayName,
			TTL:         cmd.ttl,
			Reason:      cmd.reason,
		}, now)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				fmt.Fprintf(stdout, "user invite 失败：用户名 %s 已存在且不可救回（账号已激活，或已没有未使用的邀请；曾激活过的账号请改用 admin reset 重置密码）。\n", cmd.username)
			} else {
				fmt.Fprintf(stdout, "user invite 失败：%v\n", err)
			}
			return 1
		}
		// 链接拼法与 SMTP 邀请邮件正文一致（auth.OneTimeTokenLink）。
		if res.Resent {
			fmt.Fprintf(stdout, "用户名 %s（id=%s）此前签发的邀请尚未使用：已作废旧链接，并按本次参数同步邮箱/角色后重新签发。\n",
				res.User.Username, res.User.ID)
			fmt.Fprintln(stdout, "提示：该账号已建立的终端与远程桌面连接最多 30 秒后断开。")
		} else {
			fmt.Fprintf(stdout, "已创建用户 %s（id=%s, role=%s）：未启用，等待受邀者兑换邀请。\n",
				res.User.Username, res.User.ID, res.User.Role)
		}
		fmt.Fprintf(stdout, "邀请链接（一次性，%s 前有效，仅显示这一次）：\n%s\n",
			res.ExpiresAt.UTC().Format(time.RFC3339),
			auth.OneTimeTokenLink(cfg.PublicOrigin, store.UserTokenInvite, res.RawToken))
		if cfg.PublicOrigin == "" {
			fmt.Fprintln(stdout, "提示：未设置 AIOPS_PUBLIC_ORIGIN，上方链接是相对路径；请设置后重新签发，受邀者才能在浏览器直接打开。")
		}
		fmt.Fprintln(stdout, "请通过 IM 等其他渠道把链接安全转交给本人；token 库里只存 SHA-256，无法补发。")
		return 0
	case "break-glass":
		ap, err := offline.BreakGlassApprove(ctx, st, cmd.approvalID, cmd.reason, now)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				fmt.Fprintf(stdout, "break-glass 失败：审批 %s 不是 pending（已被决策或过期）。\n", cmd.approvalID)
			} else if errors.Is(err, store.ErrNotFound) {
				fmt.Fprintf(stdout, "break-glass 失败：审批 %s 不存在。\n", cmd.approvalID)
			} else {
				fmt.Fprintf(stdout, "break-glass 失败：%v\n", err)
			}
			return 1
		}
		fmt.Fprintf(stdout, "已通过 break-glass 批准审批 %s（source=%s, command=%q），break_glass=true。\n",
			ap.ID, ap.Source, ap.Command)
		return 0
	case "sessions-revoke-all":
		n, err := offline.RevokeAllSessions(ctx, st, cmd.reason, now)
		if err != nil {
			fmt.Fprintf(stdout, "sessions revoke-all 失败：%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "已删除全部登录会话（共 %d 个），并写 sessions.revoked_all 审计；全部用户需重新登录。\n", n)
		// 本命令只删会话，不收敛任何账号/令牌状态（评审 medium：此前文案
		// 夸大为「被停用的账号随库回退重新有效时一并收敛」）。恢复备份后
		// 回退变回启用的账号，持有者用原密码即可重新登录，必须另行核对。
		fmt.Fprintln(stdout, "提示：本命令只删除会话——回退变回启用的账号其原密码仍然有效，请另行核对账号启停状态、并作废未使用的邀请与重置令牌。")
		fmt.Fprintln(stdout, "提示：已建立的终端与远程桌面连接最多 30 秒后断开。")
		return 0
	default:
		fmt.Fprintf(stdout, "未知子命令 %q\n", cmd.kind)
		return 2
	}
}

// runAnchorCommand 执行 `aiops audit anchor --out <file>`：以独立进程/只读
// 角色导出审计链头锚点（契约 12.3 第 19 条「外部 anchor 定期导出」）。
//
// 独立于 HTTP 服务：可由 cron/systemd timer 以只读 DB 账户运行，输出文件
// 由该账户独占（0600、只追加）。
func runAnchorCommand(out, reason string, stdout io.Writer) int {
	if strings.TrimSpace(out) == "" {
		fmt.Fprintln(stdout, "audit anchor：必须指定 --out <file>")
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stdout, "配置错误：%v\n", err)
		return 1
	}
	log := logx.New(cfg.LogLevel)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	st, err := postgres.Open(ctx, cfg.DatabaseURL, log)
	if err != nil {
		fmt.Fprintf(stdout, "数据库不可用：%v\n", err)
		return 1
	}
	defer st.Close()
	rec, err := offline.ExportAnchor(ctx, st)
	if err != nil {
		fmt.Fprintf(stdout, "导出 anchor 失败：%v\n", err)
		return 1
	}
	if err := offline.WriteAnchor(out, rec); err != nil {
		fmt.Fprintf(stdout, "写入 anchor 失败：%v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "已导出 anchor：head_id=%d rows=%d legacy=%d -> %s\n",
		rec.HeadID, rec.Rows, rec.Legacy, out)
	return 0
}
