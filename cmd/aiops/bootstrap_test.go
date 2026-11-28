// bootstrap_test.go 覆盖单管理员降级模式的启动告警与第二人引导
// （契约 12.3 第 25 条 / 5.10），以及 PUBLIC_ORIGIN 缺失的启动 warning。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"aiops/internal/audit"
	"aiops/internal/auth"
	"aiops/internal/config"
	"aiops/internal/store"
)

// bootstrapStore 是启动引导需要的最小存储。
type bootstrapStore struct {
	store.Store
	users  map[string]store.User
	tokens map[string]store.UserToken
	audits []store.CreateAuditParams
	outbox [][]byte
}

func newBootstrapStore() *bootstrapStore {
	return &bootstrapStore{users: map[string]store.User{}, tokens: map[string]store.UserToken{}}
}

func (s *bootstrapStore) WithTx(_ context.Context, fn func(store.Store) error) error { return fn(s) }
func (s *bootstrapStore) Users() store.UserStore                                     { return bootstrapUsers{s: s} }
func (s *bootstrapStore) AuditLogs() store.AuditStore                                { return bootstrapAudit{s: s} }
func (s *bootstrapStore) BatchJobs() store.BatchJobStore                             { return nil }
func (s *bootstrapStore) EnqueueAuditOutbox(_ context.Context, payload []byte, _ time.Time) error {
	s.outbox = append(s.outbox, payload)
	return nil
}
func (s *bootstrapStore) PendingAuditOutbox(context.Context, int) ([]store.AuditOutboxEntry, error) {
	return nil, nil
}
func (s *bootstrapStore) ProcessAuditOutbox(context.Context, []int64, time.Time) error { return nil }
func (s *bootstrapStore) LockAuditChain(context.Context) error                         { return nil }

type bootstrapUsers struct {
	store.UserStore
	s *bootstrapStore
}

func (u bootstrapUsers) Create(_ context.Context, p store.CreateUserParams) (store.User, error) {
	if _, ok := u.s.users[p.Username]; ok {
		return store.User{}, store.ErrConflict
	}
	row := store.User{
		ID: "id-" + p.Username, Username: p.Username, PasswordHash: p.PasswordHash,
		Role: p.Role, Enabled: p.Enabled, DisplayName: p.DisplayName, Email: p.Email,
	}
	u.s.users[p.Username] = row
	return row, nil
}
func (u bootstrapUsers) CreateToken(_ context.Context, p store.CreateUserTokenParams) (store.UserToken, error) {
	id := fmt.Sprintf("token-%d", len(u.s.tokens)+1)
	token := store.UserToken{
		ID: id, Kind: p.Kind, Username: p.Username, Email: p.Email, Role: p.Role,
		ExpiresAt: p.ExpiresAt, CreatorIP: p.CreatorIP, DeliveredChannel: p.DeliveredChannel,
	}
	u.s.tokens[id] = token
	return token, nil
}
func (u bootstrapUsers) MarkTokenUsed(_ context.Context, id string, at time.Time) (bool, error) {
	token, ok := u.s.tokens[id]
	if !ok || token.UsedAt != nil {
		return false, nil
	}
	t := at
	token.UsedAt = &t
	u.s.tokens[id] = token
	return true, nil
}

// pendingInvite 与生产实现同口径：未使用且未过期；unexpiredOnly=false 时
// 包含已过期邀请（过期邀请同样意味着账号没有可用密码）。
func (u bootstrapUsers) pendingInvite(username string, unexpiredOnly bool) bool {
	now := time.Now()
	for _, t := range u.s.tokens {
		if t.Kind != store.UserTokenInvite || t.UsedAt != nil || t.Username != username {
			continue
		}
		if unexpiredOnly && !t.ExpiresAt.After(now) {
			continue
		}
		return true
	}
	return false
}
func (u bootstrapUsers) PendingInvite(_ context.Context, username string) (bool, error) {
	return u.pendingInvite(username, true), nil
}
func (u bootstrapUsers) UnusedInviteToken(_ context.Context, username string) (bool, error) {
	return u.pendingInvite(username, false), nil
}
func (u bootstrapUsers) RevokeUnusedInvites(_ context.Context, username string, at time.Time) (int64, error) {
	var n int64
	for id, t := range u.s.tokens {
		if t.Kind != store.UserTokenInvite || t.UsedAt != nil || t.Username != username {
			continue
		}
		ts := at
		t.UsedAt = &ts
		u.s.tokens[id] = t
		n++
	}
	return n, nil
}
func (u bootstrapUsers) CountEnabledApprovers(context.Context) (int64, error) {
	var n int64
	for _, v := range u.s.users {
		if v.Enabled && (v.Role == store.RoleAdmin || v.Role == store.RoleApprover) {
			n++
		}
	}
	return n, nil
}
func (u bootstrapUsers) Count(context.Context) (int64, error) {
	return int64(len(u.s.users)), nil
}

func (u bootstrapUsers) ByUsername(_ context.Context, name string) (store.User, error) {
	v, ok := u.s.users[name]
	if !ok {
		return store.User{}, store.ErrNotFound
	}
	return v, nil
}

type bootstrapAudit struct {
	store.AuditStore
	s *bootstrapStore
}

func (a bootstrapAudit) Append(_ context.Context, p store.CreateAuditParams) error {
	a.s.audits = append(a.s.audits, p)
	return nil
}

func (a bootstrapAudit) List(context.Context, store.AuditFilter) ([]store.AuditLog, bool, error) {
	return nil, false, nil
}

func (a bootstrapAudit) LastHash(context.Context) (string, error) { return "", nil }

// TestBootstrapWritesSingleAdminWarning：只有一个启用管理员且未配置
// AIOPS_BOOTSTRAP_APPROVER_EMAIL 时，启动必须写 rbac_single_admin_warning，
// 管理员才能知道系统处于降级模式。
func TestBootstrapWritesSingleAdminWarning(t *testing.T) {
	st := newBootstrapStore()
	st.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	aw := audit.NewWriter(st, nil, time.Now)
	aw.Start(context.Background())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = aw.Close(ctx)
	})
	cfg := &config.Config{}
	if err := bootstrapSecondApprover(context.Background(), st, aw, auth.NewService(st, auth.Config{}), cfg, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := aw.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range st.audits {
		if row.Action == "rbac_single_admin_warning" && row.ActorType == "system" {
			found = true
			var detail map[string]any
			if err := json.Unmarshal(row.Detail, &detail); err != nil {
				t.Fatal(err)
			}
			if detail["reason"] != "single_admin_degraded" {
				t.Fatalf("detail = %v", detail)
			}
		}
	}
	if !found {
		t.Fatalf("rbac_single_admin_warning missing; audits=%+v", st.audits)
	}
}

// TestBootstrapSkipsWarningWithSecondApprover：已有第二个可用审批者时不写
// 降级告警。
func TestBootstrapSkipsWarningWithSecondApprover(t *testing.T) {
	st := newBootstrapStore()
	st.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	st.users["approver"] = store.User{ID: "user-2", Username: "approver", Role: store.RoleApprover, Enabled: true}
	aw := audit.NewWriter(st, nil, time.Now)
	aw.Start(context.Background())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = aw.Close(ctx)
	})
	if err := bootstrapSecondApprover(context.Background(), st, aw, nil, &config.Config{}, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = aw.Flush(ctx)
	for _, row := range st.audits {
		if row.Action == "rbac_single_admin_warning" {
			t.Fatal("warning must not be written when a second approver exists")
		}
	}
}

// TestApproverUsernameFromEmail：引导账号的用户名必须满足 users.username
// CHECK（小写字母数字与 ._-，首字符字母/数字）。
func TestApproverUsernameFromEmail(t *testing.T) {
	cases := map[string]string{
		"Alice.Smith@example.com": "alice.smith",
		"Ops+Team@example.com":    "ops-team",
		"@example.com":            "example.com",
	}
	for email, want := range cases {
		if got := approverUsernameFromEmail(email); got != want {
			t.Errorf("approverUsernameFromEmail(%q) = %q, want %q", email, got, want)
		}
	}
}

// TestWarnIfPublicOriginMissing：AIOPS_PUBLIC_ORIGIN 未配置时启动必须打
// warning（邀请/重置链接将不可用/不完整），且只警告不阻断；已配置时不打。
func TestWarnIfPublicOriginMissing(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	warnIfPublicOriginMissing(&config.Config{PublicOrigin: ""}, log)
	if !strings.Contains(buf.String(), slog.LevelWarn.String()) ||
		!strings.Contains(buf.String(), "AIOPS_PUBLIC_ORIGIN") {
		t.Fatalf("log = %q, want a warning naming AIOPS_PUBLIC_ORIGIN", buf.String())
	}

	buf.Reset()
	warnIfPublicOriginMissing(&config.Config{PublicOrigin: "https://opsmind.example.com"}, log)
	if buf.String() != "" {
		t.Fatalf("configured origin must not warn, log = %q", buf.String())
	}
}

// bootstrapDeliverer 记录投递的 token 明文（引导路径的 SMTP 替身）。
type bootstrapDeliverer struct{ tokens []string }

func (d *bootstrapDeliverer) DeliverToken(_ context.Context, _ store.UserTokenKind, _, _, rawToken string, _ time.Time) error {
	d.tokens = append(d.tokens, rawToken)
	return nil
}

// bootstrapAuditDetails 停止 writer 后返回已落库指定 action 的全部 detail。
func bootstrapAuditDetails(t *testing.T, st *bootstrapStore, aw *audit.Writer, action string) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := aw.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, row := range st.audits {
		if row.Action != action {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(row.Detail, &detail); err != nil {
			t.Fatalf("detail: %v", err)
		}
		out = append(out, detail)
	}
	return out
}

// newBootstrapWriter 构造并启动审计 writer，测试结束时关闭。
func newBootstrapWriter(t *testing.T, st *bootstrapStore) *audit.Writer {
	t.Helper()
	aw := audit.NewWriter(st, nil, time.Now)
	aw.Start(context.Background())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = aw.Close(ctx)
	})
	return aw
}

// TestBootstrapApproverWritesUserCreateAudit：引导创建 approver 必须写
// user.create 审计（此前是唯一不落审计的建号路径），明细不含令牌。
func TestBootstrapApproverWritesUserCreateAudit(t *testing.T) {
	st := newBootstrapStore()
	st.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	aw := newBootstrapWriter(t, st)
	d := &bootstrapDeliverer{}
	svc := auth.NewService(st, auth.Config{Deliverer: d})
	cfg := &config.Config{BootstrapApproverEmail: "second@example.com"}

	if err := bootstrapSecondApprover(context.Background(), st, aw, svc, cfg, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if len(d.tokens) != 1 {
		t.Fatalf("delivered tokens = %d, want 1", len(d.tokens))
	}
	rows := bootstrapAuditDetails(t, st, aw, "user.create")
	if len(rows) != 1 {
		t.Fatalf("user.create rows = %d, want 1: %+v", len(rows), st.audits)
	}
	if rows[0]["username"] != "second" || rows[0]["role"] != string(store.RoleApprover) ||
		rows[0]["invite_pending"] != true {
		t.Fatalf("detail = %v", rows[0])
	}
	if _, ok := rows[0]["token"]; ok {
		t.Fatalf("detail must not carry a token: %v", rows[0])
	}
	for _, row := range st.audits {
		if strings.Contains(string(row.Detail), d.tokens[0]) {
			t.Fatal("audit detail leaked the raw invite token")
		}
	}
}

// TestBootstrapReinvitesExpiredInvite：引导账号仍是待邀请状态（未启用且
// 仍持有未使用邀请）但邀请已过期时，重启必须作废旧邀请并重新签发重发，
// 写 user.invite_resent 审计——否则 30 分钟过期后引导永远不会重试。
func TestBootstrapReinvitesExpiredInvite(t *testing.T) {
	st := newBootstrapStore()
	st.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	st.users["second"] = store.User{ID: "user-2", Username: "second", Role: store.RoleApprover,
		Enabled: false, Email: "second@example.com"}
	st.tokens["token-old"] = store.UserToken{ID: "token-old", Kind: store.UserTokenInvite,
		Username: "second", Email: "second@example.com",
		ExpiresAt: time.Now().Add(-time.Minute)}
	aw := newBootstrapWriter(t, st)
	d := &bootstrapDeliverer{}
	svc := auth.NewService(st, auth.Config{Deliverer: d})
	cfg := &config.Config{BootstrapApproverEmail: "second@example.com"}

	if err := bootstrapSecondApprover(context.Background(), st, aw, svc, cfg, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if len(d.tokens) != 1 {
		t.Fatalf("delivered tokens = %d, want 1 (reissue)", len(d.tokens))
	}
	if st.tokens["token-old"].UsedAt == nil {
		t.Fatal("old invite was not revoked")
	}
	rows := bootstrapAuditDetails(t, st, aw, "user.invite_resent")
	if len(rows) != 1 {
		t.Fatalf("user.invite_resent rows = %d, want 1", len(rows))
	}
	if rows[0]["target_user_id"] != "user-2" || rows[0]["invite_pending"] != true {
		t.Fatalf("detail = %v", rows[0])
	}
	// 重发邀请只让新邀请在途，账号仍未启用——系统仍处于单管理员降级模式，
	// 本次启动必须照常写 rbac_single_admin_warning（与「邀请仍在途」分支
	// 一致，评审 low）。
	if rows := bootstrapAuditDetails(t, st, aw, "rbac_single_admin_warning"); len(rows) != 1 {
		t.Fatalf("single-admin warning rows = %d, want 1 (account still not enabled)", len(rows))
	}
}

// TestBootstrapSkipsWhenInviteStillValid：未过期邀请仍在途（或账号已激活）
// 时不重复签发、不写邀请审计。
func TestBootstrapSkipsWhenInviteStillValid(t *testing.T) {
	st := newBootstrapStore()
	st.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	st.users["second"] = store.User{ID: "user-2", Username: "second", Role: store.RoleApprover,
		Enabled: false, Email: "second@example.com"}
	st.tokens["token-live"] = store.UserToken{ID: "token-live", Kind: store.UserTokenInvite,
		Username: "second", Email: "second@example.com",
		ExpiresAt: time.Now().Add(15 * time.Minute)}
	aw := newBootstrapWriter(t, st)
	d := &bootstrapDeliverer{}
	svc := auth.NewService(st, auth.Config{Deliverer: d})
	cfg := &config.Config{BootstrapApproverEmail: "second@example.com"}

	if err := bootstrapSecondApprover(context.Background(), st, aw, svc, cfg, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if len(d.tokens) != 0 {
		t.Fatalf("delivered tokens = %d, want 0 (invite still valid)", len(d.tokens))
	}
	// 必须先 Flush 再断言：未 Flush 时 st.audits 恒空，断言什么都没验证；
	// 若恰好跨过 writer 的定时刷入，又会因本应存在的降级告警而偶发失败。
	// 系统此时仍只有单个启用管理员（降级模式）：不写任何邀请审计，但必须
	// 有一条 rbac_single_admin_warning。
	if rows := bootstrapAuditDetails(t, st, aw, "user.create"); len(rows) != 0 {
		t.Fatalf("user.create rows = %d, want 0", len(rows))
	}
	if rows := bootstrapAuditDetails(t, st, aw, "user.invite_resent"); len(rows) != 0 {
		t.Fatalf("user.invite_resent rows = %d, want 0", len(rows))
	}
	if rows := bootstrapAuditDetails(t, st, aw, "rbac_single_admin_warning"); len(rows) != 1 {
		t.Fatalf("rbac_single_admin_warning rows = %d, want 1 (degraded mode persists)", len(rows))
	}

	// 已激活账号同样跳过。
	st2 := newBootstrapStore()
	st2.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	st2.users["second"] = store.User{ID: "user-2", Username: "second", Role: store.RoleApprover,
		Enabled: true, Email: "second@example.com"}
	aw2 := newBootstrapWriter(t, st2)
	svc2 := auth.NewService(st2, auth.Config{Deliverer: &bootstrapDeliverer{}})
	if err := bootstrapSecondApprover(context.Background(), st2, aw2, svc2, cfg, nil); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if rows := bootstrapAuditDetails(t, st2, aw2, "user.invite_resent"); len(rows) != 0 {
		t.Fatalf("enabled account must be skipped, got %v", rows)
	}
}

// TestAdminPasswordForBootstrap：初始 ADMIN_PASSWORD 的强度校验只在用户表
// 为空（本次启动将真正创建 admin）时执行——EnsureAdmin 在已有用户时直接
// 返回、不会生成随机密码，非空库上打「将生成随机密码」的告警会让运维误以
// 为密码要被改掉（评审 medium）。
func TestAdminPasswordForBootstrap(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 空库 + 弱密码 → 告警并回落空串（EnsureAdmin 生成随机密码打印一次）。
	var buf bytes.Buffer
	weak := slog.New(slog.NewTextHandler(&buf, nil))
	st := newBootstrapStore()
	got, err := adminPasswordForBootstrap(context.Background(), st, "weak-pw", weak)
	if err != nil {
		t.Fatalf("empty store: %v", err)
	}
	if got != "" {
		t.Fatalf("empty store + weak password = %q, want \"\" (fall back to random)", got)
	}
	for _, want := range []string{"not applied", "printed to stdout", "aiops admin reset"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("warning %q missing %q (ops must learn the setting is inert, the real password is on stdout, and how to recover)", buf.String(), want)
		}
	}

	// 空库 + 合规密码 → 原值使用，不告警。
	st2 := newBootstrapStore()
	got, err = adminPasswordForBootstrap(context.Background(), st2, "compliant-pw-42", quiet)
	if err != nil || got != "compliant-pw-42" {
		t.Fatalf("empty store + strong password = %q, %v; want passthrough", got, err)
	}

	// 空库 + 未设置 → 空串（EnsureAdmin 自己生成），不告警。
	st3 := newBootstrapStore()
	got, err = adminPasswordForBootstrap(context.Background(), st3, "", quiet)
	if err != nil || got != "" {
		t.Fatalf("empty store + unset = %q, %v", got, err)
	}

	// 非空库 + 弱密码 → 不校验、不告警：EnsureAdmin 不会动任何账号，
	// 打「将生成随机密码」只会误导（README 明说该变量之后启动会被忽略）。
	st4 := newBootstrapStore()
	st4.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true}
	got, err = adminPasswordForBootstrap(context.Background(), st4, "weak-pw", quiet)
	if err != nil || got != "weak-pw" {
		t.Fatalf("non-empty store + weak password = %q, %v; want passthrough without warning", got, err)
	}
}
