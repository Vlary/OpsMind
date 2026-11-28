// Command aiops 是服务组装入口：只做装配，不含业务规则。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof" // 注册 /debug/pprof 到 DefaultServeMux；默认不挂载，见 pprofEnabled。
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"aiops/internal/agent"
	"aiops/internal/approvals"
	"aiops/internal/audit"
	"aiops/internal/auth"
	"aiops/internal/authz"
	"aiops/internal/batchx"
	"aiops/internal/config"
	"aiops/internal/cryptox"
	"aiops/internal/dbproxy"
	"aiops/internal/diagnosis"
	"aiops/internal/httpapi"
	"aiops/internal/inspection"
	"aiops/internal/llm"
	"aiops/internal/logx"
	"aiops/internal/monitor"
	"aiops/internal/netdev"
	"aiops/internal/rdpx"
	"aiops/internal/sshx"
	"aiops/internal/store"
	"aiops/internal/store/postgres"
	"aiops/internal/termx"
	"aiops/internal/winrmx"
)

func main() {
	// 主机侧离线恢复子命令：必须在加载配置/启动监听之前判定，且解析失败
	// 直接退出——评审 high 实测 break-glass 曾被当成普通启动又起了一个服务
	// 进程（不写审计、不改任何状态）（契约 12.3 第 11/25 条）。
	cmd, err := parseOfflineCommand(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "aiops: %v\n\n%s", err, offlineUsage)
		os.Exit(2)
	}
	if cmd != nil {
		os.Exit(runOfflineCommand(cmd, os.Args[1:], os.Stdout))
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "aiops: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	log := logx.New(cfg.LogLevel)
	log.Info("starting",
		"addr", cfg.Addr,
		"version", version(),
		"web_dir", cfg.WebDir,
		"database", cfg.RedactedDatabaseURL(),
	)
	warnIfPublicOriginMissing(cfg, log)

	masterKey, err := cryptox.LoadMasterKey(cfg.DataDir, cfg.MasterKeyB64)
	if err != nil {
		return err
	}
	cipher, err := cryptox.New(masterKey)
	if err != nil {
		return err
	}

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelStartup()

	st, err := postgres.Open(startupCtx, cfg.DatabaseURL, log)
	if err != nil {
		return err
	}

	clock := time.Now
	authSvc := auth.NewService(st, auth.Config{SessionTTL: cfg.SessionTTL, Clock: clock})
	// 00012：invite/reset token 的独立 SMTP 投递通道。此前生产装配从未注入
	// → POST /api/users 恒 503、管理员无法创建第二个账号（评审发现）。
	if derr := configureTokenDelivery(authSvc, cfg, log); derr != nil {
		st.Close()
		return derr
	}
	// 初始 ADMIN_PASSWORD 也须满足密码强度策略（契约 12.6），但不阻断启动：
	// 开发/测试环境常用弱口令起库。只在用户表为空（本次启动将真正创建
	// admin）时校验并告警——EnsureAdmin 在已有用户时直接返回、不会生成随机
	// 密码，非空库上打「将生成随机密码」会让运维误以为密码要被改掉（升级
	// 前设了弱口令、.env 里又留着 ADMIN_PASSWORD 的部署每次启动都会看到）。
	adminPassword, err := adminPasswordForBootstrap(startupCtx, st, cfg.AdminPassword, log)
	if err != nil {
		st.Close()
		return fmt.Errorf("check admin password: %w", err)
	}
	cfg.AdminPassword = adminPassword
	if err := authSvc.EnsureAdmin(startupCtx, cfg.AdminPassword, os.Stdout); err != nil {
		st.Close()
		return fmt.Errorf("ensure admin: %w", err)
	}

	auditWriter := audit.NewWriter(st, log, clock)
	// 00012（契约 12.3 第 25 条 / 5.10）：首次启动引导第二个审批者账号；
	// 否则写 rbac_single_admin_warning，让管理员知道系统处于降级模式
	// （不能执行 needs_approval、不能开终端/RDP、不能放宽 policy）。
	if err := bootstrapSecondApprover(startupCtx, st, auditWriter, authSvc, cfg, log); err != nil {
		st.Close()
		return err
	}
	limiter := auth.NewLoginLimiter(5, 12*time.Second, clock)
	approvalsSvc := approvals.NewService(st, auditWriter, cfg.ApprovalTTL, clock, log)
	registry := llm.NewRegistry(st, cipher, newLLMHTTPClient(), log)
	streams := agent.NewStreamGuard(cfg.MaxStreams)
	sshPool := sshx.New(sshx.Config{}, log)
	dbPool := dbproxy.New(dbproxy.Config{}, log)
	// W1：WinRM 连接池（password_ntlm/password_basic 服务器的测试与执行）。
	winrmPool := winrmx.New(winrmx.Config{}, log)
	// N1：网络设备 CLI 执行器（device_kind=network_device 的测试与执行；
	// SSH 通道复用 sshx 的连接与 TOFU，Telnet 通道走 netdev/telnetx）。
	netdevPool := netdev.New(netdev.Config{}, sshPool, log)
	// W3：终端会话治理（PTY↔WS 桥 + asciinema 录制），复用 SSH 池拨 PTY。
	termManager := termx.NewManager(termx.Config{
		MaxSessions:   cfg.TermMaxSessions,
		IdleTimeout:   cfg.TermIdleTimeout,
		MaxDuration:   cfg.TermMaxDuration,
		RecordingsDir: cfg.RecordingsDir,
	}, st, sshPool, auditWriter, clock, log)
	// W4：RDP 网关（guacd 透传 + .guac 录制）；GuacdAddr 为空时 Open
	// 返回 GUACD_UNAVAILABLE，治理循环无会话可管，构造始终安全。
	rdpGateway := rdpx.NewGateway(rdpx.Config{
		Addr:          cfg.GuacdAddr,
		MaxSessions:   cfg.RdpMaxSessions,
		IdleTimeout:   cfg.RdpIdleTimeout,
		MaxDuration:   cfg.RdpMaxDuration,
		RecordingsDir: cfg.RdpRecordingsDir,
	}, st, auditWriter, cipher, clock, log)
	// 00012：交互会话每 30 秒复检用户 enabled/terminal 权限——停用/降级后
	// 既有 WS 必须断开（评审发现：仅删 auth session 不够）。
	interactiveAuthorizer := func(ctx context.Context, userID string) error {
		u, err := st.Users().ByID(ctx, userID)
		if err != nil {
			return err
		}
		if !u.Enabled {
			return errors.New("user disabled")
		}
		if !authz.Has(u.Role, authz.PermTerminal) {
			return errors.New("permission revoked")
		}
		return nil
	}
	// 契约 12.3 第 13 条：WS 每 30 秒用 Sessions.Get(sessionID) 复检会话
	// 仍存在且未过期（logout/TTL 后既有 shell 必须断开）。
	interactiveSessionAuthorizer := func(ctx context.Context, userID, authSessionID string) error {
		if err := interactiveAuthorizer(ctx, userID); err != nil {
			return err
		}
		if authSessionID == "" {
			return nil
		}
		session, err := st.Sessions().Get(ctx, authSessionID)
		if err != nil {
			return errors.New("auth session is gone")
		}
		if !session.ExpiresAt.After(clock().UTC()) {
			return errors.New("auth session expired")
		}
		return nil
	}
	termManager.SetAuthorizer(interactiveAuthorizer)
	rdpGateway.SetAuthorizer(interactiveAuthorizer)
	termManager.SetSessionAuthorizer(interactiveSessionAuthorizer)
	rdpGateway.SetSessionAuthorizer(interactiveSessionAuthorizer)

	runner := agent.NewRunner(
		st, registry, sshPool, dbPool, approvalsSvc, auditWriter, cipher,
		agent.RunnerConfig{StreamMaxDuration: cfg.StreamMaxDuration}, clock, log,
	)
	runner.SetNetCLIExecutor(netdevPool)

	// 五期 M3：批量操作编排（契约 5.18）。网络设备执行通道经注入适配
	//（batchx 不 import netcli，签名同 containerx.ExecFunc——httpapi 同款
	// 辅助适配：凭据解密 + netdevPool 单条 CLI 执行）。
	batchSvc := batchx.NewService(batchx.ServiceConfig{}, st, approvalsSvc, sshPool, winrmPool, cipher, auditWriter, clock, log)
	batchSvc.SetNetExecFactory(netExecFactory(cipher, netdevPool))
	runner.SetBatchExecutor(batchSvc)

	// 五期 M2：AI 自诊断引擎 + 定时巡检管理器（契约 5.16/5.17）。固定上限
	// 配置（11 节）；契约 2.1 第 6 步的启动顺序在下方 Start 调用链保证
	//（诊断引擎先于 monitor 评估器 Start；告警评估器触发自动诊断经
	// monitor.Manager.SetDiagnosisStarter 注入的回调回到 diagEngine）。
	diagEngine := diagnosis.NewEngine(diagnosis.DefaultEngineConfig(), st, registry,
		sshPool, winrmPool, cipher, auditWriter, clock, log)
	inspectMgr := inspection.NewManager(inspection.DefaultManagerConfig(), st,
		sshPool, winrmPool, cipher, nil, clock, log)
	inspectMgr.SetAuditWriter(auditWriter)
	runner.AttachPhase5(diagEngine, inspectMgr)

	// 五期 M1：监控告警管理器（采集/评估/通知投递/30 天保留四循环——
	// 契约 5.15）。CollectorConfig.Enabled=true 是进程级总开关：运行时
	// 启停由 settings["monitor.collector"] 控制（缺省 enabled=true，
	// 变更下一轮生效）；其余上限由 NormalizeCollectorConfig 钳到契约
	// 固定值。critical 告警的自动诊断经回调注入（monitor 不 import
	// diagnosis——契约 5.15 包边界）。
	monitorMgr := monitor.NewManager(monitor.CollectorConfig{Enabled: true},
		monitor.NotifyConfig{}, st, sshPool, winrmPool, cipher, auditWriter, clock, log)
	monitorMgr.SetDiagnosisStarter(func(ctx context.Context, ev store.AlertEvent) {
		eventID := ev.ID
		if _, err := diagEngine.Create(ctx, store.CreateDiagnosisParams{
			ServerID: ev.ServerID, AlertEventID: &eventID, Trigger: store.DiagnosisTriggerAlert,
		}); err != nil {
			log.Warn("monitor_auto_diagnose_create_failed",
				"server_id", ev.ServerID, "error", err.Error())
		}
	})

	deps := &httpapi.Deps{
		Config:    cfg,
		Log:       log,
		Store:     st,
		Cipher:    cipher,
		Auth:      authSvc,
		Limiter:   limiter,
		Approvals: approvalsSvc,
		LLM:       registry,
		Agent:     runner,
		SSH:       sshPool,
		WinRM:     winrmPool,
		NetCLI:    netdevPool,
		DB:        dbPool,
		Term:      termManager,
		RDP:       rdpGateway,
		Diagnosis: diagEngine,
		Inspect:   inspectMgr,
		Monitor:   monitorMgr,
		Batch:     batchSvc,
		Audit:     auditWriter,
		Streams:   streams,
		Clock:     clock,
		Version:   version(),
	}

	router := httpapi.NewRouter(deps)
	handler := http.Handler(router)
	if pprofEnabled() {
		handler = withPprof(router, authSvc)
		log.Info("pprof endpoints enabled", "prefix", "/debug/pprof", "auth", "session cookie required")
	}
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 审计 writer 与审批 sweeper 不订阅 signal ctx：SIGTERM 后 HTTP 还有最长
	// 30s 的排空窗口，期间在途流的审计事件与 pending 审批仍需正常处理；
	// 它们由 shutdown() 在 HTTP 排空完成后按序显式停止（Approvals.Stop →
	// Audit.Close → 池/存储关闭），提前停止会把排空期事件全部丢进 ErrClosed。
	auditWriter.Start(context.Background())
	approvalsSvc.Start(context.Background())
	authSvc.Start()
	// 五期 M3：批量过期扫描（与审批 sweeper 同语义：不订阅 signal ctx，
	// 排空期内仍需收敛 awaiting_approval 台；由 shutdown 在审批后停止）。
	batchSvc.Start(context.Background())
	// 五期 M2：诊断引擎先于告警评估器启动（契约 2.1 第 6 步——评估器触发
	// 自动诊断时引擎必须就绪）；巡检 cron tick 随后启动。
	diagEngine.Start(context.Background())
	inspectMgr.Start(context.Background())
	// 五期 M1：监控四循环最后启动（契约 2.1 第 6 步：诊断引擎已就绪，
	// 评估器的自动诊断回调才可能被触发）。
	monitorMgr.Start(context.Background())
	// 服务关闭时取消全部活跃 SSE 流：Shutdown 不影响活跃请求，30 分钟的长流
	// 只有被主动取消才能在排空预算内结束并完成最终落库（WithoutCancel+5s）。
	srv.RegisterOnShutdown(func() {
		log.Info("shutdown: cancelling active streams")
		streams.ShutdownActive()
	})

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	log.Info("http listening", "addr", cfg.Addr)

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil {
			shutdown(log, srv, deps)
			return err
		}
		shutdown(log, srv, deps)
		return nil
	}

	shutdown(log, srv, deps)
	log.Info("shutdown complete")
	return nil
}

// shutdown 按依赖逆序关闭：HTTP → 会话清理 → 审批扫描 → 终端/RDP 封盘
// → 审计 flush → 连接池。终端与 RDP 的 Shutdown 会同步封盘并等待
// session.end 审计事件入队（各 ≤2s），必须先于 Audit.Close 完成，
// 否则关闭事件的落库会丢进 ErrClosed。
func shutdown(log *slog.Logger, srv *http.Server, deps *httpapi.Deps) {
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 30*time.Second)
	if err := srv.Shutdown(httpCtx); err != nil {
		log.Error("http shutdown failed", "error", err)
	}
	cancelHTTP()

	if deps.Auth != nil {
		deps.Auth.Stop()
	}
	if deps.Approvals != nil {
		deps.Approvals.Stop()
	}
	if deps.Batch != nil {
		deps.Batch.Stop()
	}
	// 五期 M2：巡检/诊断同步收尾各 ≤5s（契约 11 节停机语义——进行中的
	// 诊断会话由 Engine.Stop 置 failed(SERVER_SHUTTING_DOWN)）。
	// 五期 M1：监控循环先于巡检/诊断停止（启动逆序；且停诊断引擎前
	// 评估器不得再触发新的自动诊断会话）。
	if deps.Monitor != nil {
		deps.Monitor.Stop()
	}
	if deps.Inspect != nil {
		deps.Inspect.Stop()
	}
	if deps.Diagnosis != nil {
		deps.Diagnosis.Stop()
	}
	if deps.Term != nil {
		termCtx, cancelTerm := context.WithTimeout(context.Background(), 5*time.Second)
		deps.Term.Shutdown(termCtx)
		cancelTerm()
	}
	if deps.RDP != nil {
		rdpCtx, cancelRdp := context.WithTimeout(context.Background(), 5*time.Second)
		deps.RDP.Shutdown(rdpCtx)
		cancelRdp()
	}
	if deps.Audit != nil {
		auditCtx, cancelAudit := context.WithTimeout(context.Background(), 5*time.Second)
		if err := deps.Audit.Close(auditCtx); err != nil {
			log.Error("audit close failed", "error", err)
		}
		cancelAudit()
	}
	if deps.SSH != nil {
		_ = deps.SSH.Close()
	}
	if deps.WinRM != nil {
		_ = deps.WinRM.Close()
	}
	if deps.NetCLI != nil {
		_ = deps.NetCLI.Close()
	}
	if deps.DB != nil {
		_ = deps.DB.Close()
	}
	if deps.LLM != nil {
		deps.LLM.Close()
	}
	if deps.Store != nil {
		deps.Store.Close()
	}
}

// newLLMHTTPClient 构造 LLM 上游 HTTP client：不设全局 Timeout，避免截断流。
func newLLMHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 120 * time.Second,
			MaxIdleConns:          50,
			MaxIdleConnsPerHost:   20,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// adminPasswordForBootstrap 决定本次启动交给 EnsureAdmin 的 admin 密码：
//
//   - 用户表非空：EnsureAdmin 会直接返回、不动任何账号，跳过校验与告警，
//     原值透传（EnsureAdmin 对非空库不使用它）；
//   - 用户表为空（将真正创建 admin）：ADMIN_PASSWORD 满足策略则原值使用；
//     不满足时打 warning 并返回空串——EnsureAdmin 将生成随机密码打印一次。
//     warning 必须说清三件事：设置的密码未生效、实际密码在标准输出、可用
//     `aiops admin reset --user admin` 恢复（README 明说该变量只在首次启动
//     生效，运维容易误读这条告警）。
func adminPasswordForBootstrap(ctx context.Context, st store.Store, adminPassword string, log *slog.Logger) (string, error) {
	n, err := st.Users().Count(ctx)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return adminPassword, nil
	}
	if adminPassword == "" {
		return "", nil
	}
	if err := auth.ValidateNewPassword(adminPassword, "admin"); err != nil {
		log.Warn("ADMIN_PASSWORD rejected by password policy; it was not applied, a random password will be generated and printed to stdout once; recover later with `aiops admin reset --user admin`",
			"reason", auth.PasswordInvalidMessage(err))
		return "", nil
	}
	return adminPassword, nil
}

// bootstrapSecondApprover 在启动时确保存在第二个可用审批者（契约 12.3 第
// 25 条 / 5.10）：
//
//   - 配置了 AIOPS_BOOTSTRAP_APPROVER_EMAIL 时，为它创建 approver 邀请并经
//     SMTP 投递（已存在同名/同邮箱账号则跳过）；
//   - 否则（或投递失败）写 rbac_single_admin_warning 审计，管理员在审计页
//     能看到「当前为单管理员降级模式」。
//
// 引导失败不阻断启动：恢复路径是主机侧 CLI，而进程起不来会让唯一管理员
// 连登录都做不到。失败原因写日志。
func bootstrapSecondApprover(ctx context.Context, st store.Store, aw *audit.Writer,
	authSvc *auth.Service, cfg *config.Config, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	approvers, err := st.Users().CountEnabledApprovers(ctx)
	if err != nil {
		log.Warn("rbac_bootstrap_approver_count_failed", "error", err.Error())
		return nil
	}
	if approvers >= 2 {
		return nil
	}
	// invitedNew 仅在本次启动**新创建** approver（第二人真正补上）时非空：
	// 重发邀请与「邀请仍在途」都不改变「仍只有单个启用管理员」的降级事实
	//（账号仍未启用），必须继续落 rbac_single_admin_warning（评审 low：
	// 此前重发分支会跳过告警，系统明明仍处于降级模式）。
	invitedNew := ""
	if cfg.BootstrapApproverEmail != "" && authSvc != nil && authSvc.CanDeliver() {
		username := approverUsernameFromEmail(cfg.BootstrapApproverEmail)
		existing, uerr := st.Users().ByUsername(ctx, username)
		switch {
		case errors.Is(uerr, store.ErrNotFound):
			raw, _, terr := auth.NewSessionToken()
			if terr == nil {
				hash, herr := auth.HashPassword(raw)
				if herr == nil {
					if cerr := st.WithTx(ctx, func(tx store.Store) error {
						u, cerr := tx.Users().Create(ctx, store.CreateUserParams{
							Username: username, PasswordHash: hash, Role: store.RoleApprover,
							Enabled: false, Email: cfg.BootstrapApproverEmail, DisplayName: username,
						})
						if cerr != nil {
							return cerr
						}
						if _, ierr := authSvc.IssueInviteTokenTx(ctx, tx, u, store.RoleApprover, "", ""); ierr != nil {
							return ierr
						}
						invitedNew = u.ID
						return nil
					}); cerr != nil {
						log.Warn("rbac_bootstrap_approver_failed", "username", username, "error", cerr.Error())
					} else {
						log.Info("rbac_bootstrap_approver_invited", "username", username, "email", cfg.BootstrapApproverEmail)
						// 引导建号必须写 user.create 审计（明细不含令牌）：
						// 「谁在何时被授权进入系统」要在审计页可查——此前
						// 引导是唯一不落审计的建号路径。引导没有 HTTP 上下文，
						// 走 audit.Writer 异步通道（worker 随后 Start，事件
						// 先入队缓冲不丢）。
						enqueueBootstrapAudit(ctx, aw, audit.Event{
							ActorType: "system", ActorID: "system",
							Action: "user.create", ResourceType: "user", ResourceID: invitedNew,
							Detail: map[string]any{
								"target_user_id": invitedNew,
								"username":       username,
								"role":           string(store.RoleApprover),
								"invite_pending": true,
								"via":            "bootstrap",
							},
						}, log)
					}
				}
			}
		case uerr == nil:
			// 账号已存在：已激活跳过；仍是待邀请且已无未过期邀请（首次
			// 邀请 30 分钟过期后重启）则作废旧邀请并重新签发重发。
			reinviteBootstrapApprover(ctx, st, aw, authSvc, username, existing, log)
		default:
			log.Warn("rbac_bootstrap_approver_failed", "username", username, "error", uerr.Error())
		}
	}
	if invitedNew != "" {
		return nil
	}
	// 未配置/引导失败：如实写降级告警（审计页可检索）。
	detail := map[string]any{
		"reason":            "single_admin_degraded",
		"enabled_approvers": approvers,
		"bootstrap_email":   cfg.BootstrapApproverEmail,
		"hint":              "create a second admin/approver, or use aiops break-glass / aiops admin reset",
	}
	ctx2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if aw != nil {
		if err := aw.Enqueue(ctx2, audit.Event{
			ActorType: "system", ActorID: "system",
			Action: "rbac_single_admin_warning", ResourceType: "system", Detail: detail,
		}); err != nil {
			log.Warn("rbac_single_admin_warning_audit_failed", "error", err.Error())
		}
	}
	log.Warn("rbac_single_admin_warning",
		"reason", "only one enabled admin/approver",
		"enabled_approvers", approvers,
		"effect", "needs_approval execution, terminal/RDP and policy widening are disabled")
	return nil
}

// enqueueBootstrapAudit 在引导事务提交后补写审计（异步 writer，失败只记
// 日志——引导本身已成功，审计不阻断启动）。
func enqueueBootstrapAudit(ctx context.Context, aw *audit.Writer, ev audit.Event, log *slog.Logger) {
	if aw == nil {
		return
	}
	ctx2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := aw.Enqueue(ctx2, ev); err != nil {
		log.Warn("rbac_bootstrap_audit_failed", "action", ev.Action, "error", err.Error())
	}
}

// reinviteBootstrapApprover 处理引导账号已存在的情况（契约 12.3 第 25 条）：
//   - 已激活 → 跳过；
//   - 未启用但已无未使用邀请（邀请被兑换后账号又被停用等）→ 跳过（那属于
//     重置/启停流程，重新发邀请会变相重置凭据）；
//   - 仍是待邀请状态（未启用且仍持有未使用邀请）但已无未过期的邀请 →
//     作废旧邀请、重新签发并重发，写 user.invite_resent 审计。
//
// 返回被重新邀请的用户 id（未重发返回空串）。
func reinviteBootstrapApprover(ctx context.Context, st store.Store, aw *audit.Writer,
	authSvc *auth.Service, username string, existing store.User, log *slog.Logger) string {
	if existing.Enabled {
		log.Info("rbac_bootstrap_approver_exists", "username", username)
		return ""
	}
	unused, uerr := st.Users().UnusedInviteToken(ctx, username)
	if uerr != nil {
		log.Warn("rbac_bootstrap_approver_failed", "username", username, "error", uerr.Error())
		return ""
	}
	if !unused {
		log.Info("rbac_bootstrap_approver_exists", "username", username,
			"reason", "disabled account without an unused invite is not pending-invite state")
		return ""
	}
	pending, perr := st.Users().PendingInvite(ctx, username)
	if perr != nil {
		log.Warn("rbac_bootstrap_approver_failed", "username", username, "error", perr.Error())
		return ""
	}
	if pending {
		// 未过期邀请仍在途：等受邀者兑换，不重复签发。
		log.Info("rbac_bootstrap_approver_exists", "username", username,
			"reason", "an unexpired invite is already outstanding")
		return ""
	}
	role := existing.Role
	var reinvited string
	if cerr := st.WithTx(ctx, func(tx store.Store) error {
		if _, rerr := tx.Users().RevokeUnusedInvites(ctx, username, time.Now().UTC()); rerr != nil {
			return rerr
		}
		if _, ierr := authSvc.IssueInviteTokenTx(ctx, tx, existing, role, "", ""); ierr != nil {
			return ierr
		}
		reinvited = existing.ID
		return nil
	}); cerr != nil {
		log.Warn("rbac_bootstrap_approver_reinvite_failed", "username", username, "error", cerr.Error())
		return ""
	}
	log.Info("rbac_bootstrap_approver_reinvited", "username", username)
	enqueueBootstrapAudit(ctx, aw, audit.Event{
		ActorType: "system", ActorID: "system",
		Action: "user.invite_resent", ResourceType: "user", ResourceID: reinvited,
		Detail: map[string]any{
			"target_user_id": reinvited,
			"username":       username,
			"role":           string(role),
			"invite_pending": true,
			"via":            "bootstrap",
		},
	}, log)
	return reinvited
}

// approverUsernameFromEmail 由邮箱生成合法 username（契约 4.1 字符集）。
func approverUsernameFromEmail(email string) string {
	base := strings.ToLower(strings.TrimSpace(email))
	if i := strings.Index(base, "@"); i > 0 {
		base = base[:i]
	}
	out := make([]rune, 0, len(base))
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			out = append(out, r)
		default:
			out = append(out, '-')
		}
	}
	s := strings.Trim(string(out), ".-_")
	if s == "" || !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= '0' && s[0] <= '9') {
		s = "approver-" + s
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// warnIfPublicOriginMissing 在 AIOPS_PUBLIC_ORIGIN 未配置时打 warning：
// 邀请/重置链接以它为前缀，缺失时只能是相对路径，邮件里的链接无法在
// 浏览器直接打开。只警告不阻断启动——HTTP 服务本身不依赖该变量。
func warnIfPublicOriginMissing(cfg *config.Config, log *slog.Logger) {
	if cfg.PublicOrigin == "" {
		log.Warn("AIOPS_PUBLIC_ORIGIN is not set; invite/reset links will be incomplete or unusable（邀请与重置链接将不可用/不完整）")
	}
}

// configureTokenDelivery 按配置注入 invite/reset token 投递通道。
// 未配置 SMTP 时保持无通道（API 503），绝不签发无法送达的 token。
func configureTokenDelivery(svc *auth.Service, cfg *config.Config, log *slog.Logger) error {
	if cfg.SmtpHost == "" {
		log.Warn("invite/reset token delivery not configured; POST /api/users will return 503 until AIOPS_SMTP_HOST is set")
		return nil
	}
	deliverer, err := auth.NewSMTPDeliverer(auth.SMTPConfig{
		Host: cfg.SmtpHost, Port: cfg.SmtpPort,
		Username: cfg.SmtpUsername, Password: cfg.SmtpPassword,
		From: cfg.SmtpFrom, UseTLS: cfg.SmtpUseTLS, ImplicitTLS: cfg.SmtpImplicitTLS,
		PublicOrigin: cfg.PublicOrigin,
	})
	if err != nil {
		return fmt.Errorf("configure smtp delivery: %w", err)
	}
	svc.SetDeliverer(deliverer)
	// 启动日志必须写明实际 TLS 模式（走查 high：运维按 README 配 587，
	// 旧实现却按 implicit TLS 握手，失败时无从判断）。
	log.Info("invite/reset token delivery configured",
		"channel", "smtp", "host", cfg.SmtpHost, "port", cfg.SmtpPort,
		"tls_mode", string(deliverer.TLSMode()))
	return nil
}

// pprofEnabled 读取 AIOPS_PPROF；默认关闭，生产行为不变。
func pprofEnabled() bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("AIOPS_PPROF")))
	return err == nil && v
}

// withPprof 在主路由前挂载 /debug/pprof（仅在 AIOPS_PPROF 打开时被使用）。
//
// pprof 端点暴露进程内部状态（cmdline、堆、goroutine 栈、trace），必须与
// API 同等鉴权：要求管理员会话 Cookie（opsmind_session），匿名访问一律 401。
// 此前独立 mux 完全绕过 requireAuth，开一次排查开关就让端点整网可达。
func withPprof(next http.Handler, authSvc *auth.Service) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/debug/pprof/", requireSession(http.DefaultServeMux, authSvc))
	mux.Handle("/", next)
	return mux
}

// sessionAuthenticator 是 requireSession 的最小依赖（*auth.Service 实现），
// 便于单测覆盖 pprof 权限门。
type sessionAuthenticator interface {
	Authenticate(ctx context.Context, rawToken string) (store.User, error)
}

// requireSession 校验 opsmind_session Cookie + pprof 权限后放行：
//   - 无会话/会话失效 → 401；
//   - must_change_password=true → 403（契约 12.3 第 2 条）；
//   - 角色没有 debug:read（auditor/approver/operator）
//     → 403 —— pprof 暴露堆、goroutine、cmdline、trace，等同管理员排障面。
//
// authSvc 为 nil 时端点视为不存在（404）。
func requireSession(next http.Handler, authSvc sessionAuthenticator) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authSvc == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		cookie, err := r.Cookie(httpapi.SessionCookieName)
		if err != nil || cookie.Value == "" {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		user, err := authSvc.Authenticate(r.Context(), cookie.Value)
		if err != nil {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if user.MustChangePassword {
			http.Error(w, "password change required", http.StatusForbidden)
			return
		}
		if !authz.Has(user.Role, authz.PermPprof) {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// netExecFactory 构造批量编排的网络设备执行通道工厂（契约 5.18：batchx
// 不 import netcli，网络设备执行经注入适配，签名同 containerx.ExecFunc；
// httpapi 同款辅助——凭据解密绑定闭包，命令单条原样发送）。
func netExecFactory(cipher *cryptox.Cipher, pool netdev.Executor) batchx.NetExecFactory {
	return func(srv store.Server) (batchx.ExecFunc, error) {
		if srv.AuthMethod != store.AuthMethodPassword {
			return nil, errors.New("batch: network devices require password auth")
		}
		pw, err := cipher.Decrypt(srv.PasswordEncrypted)
		if err != nil {
			return nil, err
		}
		enable, err := cipher.Decrypt(srv.EnableSecretEncrypted)
		if err != nil {
			return nil, err
		}
		port := srv.Port
		if port == 0 {
			port = 22
		}
		target := netdev.Target{
			ServerID:     srv.ID,
			Brand:        netdev.BrandOf(srv.NetdevBrand),
			AccessProto:  srv.AccessProto,
			Host:         srv.Host,
			Port:         port,
			Username:     srv.Username,
			Password:     pw,
			EnableSecret: enable,
			KnownHostKey: srv.HostKeyPublic,
		}
		return func(ctx context.Context, command string, timeout time.Duration) (batchx.ExecResult, error) {
			out, err := pool.Execute(ctx, target, netdev.RunRequest{
				Command: command, Timeout: timeout, MaxOutputBytes: 262144,
			})
			if err != nil {
				return batchx.ExecResult{}, err
			}
			return batchx.ExecResult{
				ExitCode: out.ExitCode, Combined: out.Combined,
				Truncated: out.Truncated, DurationMS: out.DurationMS,
			}, nil
		}, nil
	}
}
