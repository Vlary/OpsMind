// offline_test.go 覆盖主机侧离线恢复/建号（契约 12.3 第 11/25 条）：
//
//   - ResetAdmin 生成新随机密码替换 password_hash、置 must_change_password=
//     true、吊销全部会话、收敛待处理审批，并写 admin.offline_reset 审计；
//   - InviteUser 创建未启用用户行、签发一次性邀请令牌并写 user.create 审计；
//   - BreakGlassApprove 只批准 pending 审批、置 break_glass=true，且重复
//     批准返回 ErrConflict；
//   - 审计载荷含 reason/host_user。
package offline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"aiops/internal/audit"
	"aiops/internal/auth"
	"aiops/internal/rbacops"
	"aiops/internal/store"
)

// fakeStore 是离线路径需要的最小存储（用户/会话/审批/令牌/审计/outbox）。
type fakeStore struct {
	store.Store
	mu        sync.Mutex
	users     map[string]store.User
	sessions  map[string]store.Session
	approvals map[string]store.Approval
	tokens    map[string]store.UserToken
	audits    []store.CreateAuditParams
	outbox    [][]byte
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		users:     map[string]store.User{},
		sessions:  map[string]store.Session{},
		approvals: map[string]store.Approval{},
		tokens:    map[string]store.UserToken{},
	}
}

func (f *fakeStore) WithTx(_ context.Context, fn func(store.Store) error) error {
	return fn(f)
}
func (f *fakeStore) Users() store.UserStore       { return fakeUsers{f: f} }
func (f *fakeStore) Sessions() store.SessionStore { return fakeSessions{f: f} }
func (f *fakeStore) Approvals() store.ApprovalStore {
	return fakeApprovals{f: f}
}
func (f *fakeStore) AuditLogs() store.AuditStore { return fakeAudit{f: f} }

// BatchJobs 显式返回 nil：离线路径的 rbacops 会探测可选批量收敛能力，
// 嵌入的 store.Store 为 nil 时直接调用提升方法会 panic。
func (f *fakeStore) BatchJobs() store.BatchJobStore { return nil }

func (f *fakeStore) EnqueueAuditOutbox(_ context.Context, payload []byte, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outbox = append(f.outbox, append([]byte(nil), payload...))
	return nil
}
func (f *fakeStore) PendingAuditOutbox(context.Context, int) ([]store.AuditOutboxEntry, error) {
	return nil, nil
}
func (f *fakeStore) ProcessAuditOutbox(context.Context, []int64, time.Time) error { return nil }
func (f *fakeStore) LockAuditChain(context.Context) error                         { return nil }

type fakeUsers struct {
	store.UserStore
	f *fakeStore
}

func (u fakeUsers) ByUsername(_ context.Context, username string) (store.User, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	v, ok := u.f.users[username]
	if !ok {
		return store.User{}, store.ErrNotFound
	}
	return v, nil
}
func (u fakeUsers) SetMustChangePassword(_ context.Context, id string, mustChange bool, at time.Time) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for name, v := range u.f.users {
		if v.ID == id {
			v.MustChangePassword = mustChange
			v.UpdatedAt = at
			u.f.users[name] = v
			return nil
		}
	}
	return store.ErrNotFound
}
func (u fakeUsers) Create(_ context.Context, p store.CreateUserParams) (store.User, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	id := fmt.Sprintf("id-%s", p.Username)
	row := store.User{
		ID: id, Username: p.Username, PasswordHash: p.PasswordHash,
		Role: p.Role, Enabled: p.Enabled, DisplayName: p.DisplayName,
		Email: p.Email,
	}
	u.f.users[p.Username] = row
	return row, nil
}
func (u fakeUsers) Update(_ context.Context, id string, p store.UpdateUserParams) (store.User, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for name, v := range u.f.users {
		if v.ID != id {
			continue
		}
		if p.Role != nil {
			v.Role = *p.Role
		}
		if p.DisplayName != nil {
			v.DisplayName = *p.DisplayName
		}
		if p.Email != nil {
			v.Email = *p.Email
		}
		v.UpdatedAt = p.UpdatedAt
		u.f.users[name] = v
		return v, nil
	}
	return store.User{}, store.ErrNotFound
}
func (u fakeUsers) UnusedInviteToken(_ context.Context, username string) (bool, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for _, t := range u.f.tokens {
		if t.Kind == store.UserTokenInvite && t.UsedAt == nil && t.Username == username {
			return true, nil
		}
	}
	return false, nil
}
func (u fakeUsers) RevokeUnusedInvites(_ context.Context, username string, at time.Time) (int64, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	var n int64
	for id, t := range u.f.tokens {
		if t.Kind != store.UserTokenInvite || t.UsedAt != nil || t.Username != username {
			continue
		}
		ts := at
		t.UsedAt = &ts
		u.f.tokens[id] = t
		n++
	}
	return n, nil
}
func (u fakeUsers) UpdatePassword(_ context.Context, id string, p store.UpdatePasswordParams) error {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for name, v := range u.f.users {
		if v.ID == id {
			v.PasswordHash = p.PasswordHash
			if p.MustChangePassword != nil {
				v.MustChangePassword = *p.MustChangePassword
			}
			v.UpdatedAt = p.UpdatedAt
			u.f.users[name] = v
			return nil
		}
	}
	return store.ErrNotFound
}
func (u fakeUsers) CreateToken(_ context.Context, p store.CreateUserTokenParams) (store.UserToken, error) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	id := fmt.Sprintf("token-%d", len(u.f.tokens)+1)
	token := store.UserToken{
		ID: id, Kind: p.Kind, UserID: p.UserID, Username: p.Username,
		Email: p.Email, Role: p.Role, ExpiresAt: p.ExpiresAt,
		CreatorIP: p.CreatorIP, DeliveredChannel: p.DeliveredChannel,
		CreatedAt: p.CreatedAt,
	}
	u.f.tokens[id] = token
	return token, nil
}

type fakeSessions struct {
	store.SessionStore
	f *fakeStore
}

func (s fakeSessions) DeleteByUser(_ context.Context, userID string) error {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	for id, v := range s.f.sessions {
		if v.UserID == userID {
			delete(s.f.sessions, id)
		}
	}
	return nil
}
func (s fakeSessions) RevokeAllSessions(context.Context) (int64, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	n := int64(len(s.f.sessions))
	s.f.sessions = map[string]store.Session{}
	return n, nil
}

type fakeApprovals struct {
	store.ApprovalStore
	f *fakeStore
}

func (a fakeApprovals) ExpirePendingByUser(_ context.Context, userID, note string, at time.Time) ([]store.Approval, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	expired := make([]store.Approval, 0, len(a.f.approvals))
	for id, v := range a.f.approvals {
		if v.RequestedBy == userID && v.Status == store.ApprovalPending {
			v.Status = store.ApprovalExpired
			v.Note = note
			t := at
			v.DecidedAt = &t
			a.f.approvals[id] = v
			expired = append(expired, v)
		}
	}
	return expired, nil
}
func (a fakeApprovals) ExpireApprovedGrantsByUser(context.Context, string, string, time.Time) ([]store.Approval, error) {
	return nil, nil
}
func (a fakeApprovals) Get(_ context.Context, id string) (store.Approval, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	v, ok := a.f.approvals[id]
	if !ok {
		return store.Approval{}, store.ErrNotFound
	}
	return v, nil
}
func (a fakeApprovals) ApproveBreakGlass(_ context.Context, id, note string, at time.Time) (store.Approval, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	v, ok := a.f.approvals[id]
	if !ok {
		return store.Approval{}, store.ErrNotFound
	}
	if v.Status != store.ApprovalPending {
		return store.Approval{}, store.ErrConflict
	}
	v.Status = store.ApprovalApproved
	v.Note = note
	v.BreakGlass = true
	t := at
	v.DecidedAt = &t
	a.f.approvals[id] = v
	return v, nil
}

type fakeAudit struct {
	store.AuditStore
	f *fakeStore
}

func (a fakeAudit) Append(_ context.Context, p store.CreateAuditParams) error {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	a.f.audits = append(a.f.audits, p)
	return nil
}
func (a fakeAudit) List(context.Context, store.AuditFilter) ([]store.AuditLog, bool, error) {
	return nil, false, nil
}
func (a fakeAudit) LastHash(context.Context) (string, error) { return audit.ZeroHash, nil }

func seedUser(f *fakeStore, id, username string) {
	f.users[username] = store.User{ID: id, Username: username, Role: store.RoleAdmin, Enabled: true, PasswordHash: "old-hash"}
	f.sessions["sess-1"] = store.Session{ID: "sess-1", UserID: id}
	f.sessions["sess-2"] = store.Session{ID: "sess-2", UserID: id}
}

func TestResetAdminForcesPasswordChangeAndRevokes(t *testing.T) {
	st := newFakeStore()
	seedUser(st, "user-1", "admin")
	st.approvals["ap-1"] = store.Approval{ID: "ap-1", RequestedBy: "user-1", Status: store.ApprovalPending}

	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	u, newPassword, err := ResetAdmin(context.Background(), st, "admin", "admin locked out", now)
	if err != nil {
		t.Fatalf("ResetAdmin: %v", err)
	}
	if u.ID != "user-1" || !u.MustChangePassword {
		t.Fatalf("returned user = %+v", u)
	}
	if !st.users["admin"].MustChangePassword {
		t.Fatal("must_change_password was not set")
	}
	// 缺陷 B：reset 必须真正替换密码哈希，而不是只标记改密。
	if st.users["admin"].PasswordHash == "old-hash" {
		t.Fatal("password hash was not replaced")
	}
	if !auth.VerifyPassword(st.users["admin"].PasswordHash, newPassword) {
		t.Fatal("stored hash must verify against the newly generated password")
	}
	if len(st.sessions) != 0 {
		t.Fatalf("sessions = %d, want 0", len(st.sessions))
	}
	if st.approvals["ap-1"].Status != store.ApprovalExpired {
		t.Fatalf("pending approval = %s, want expired", st.approvals["ap-1"].Status)
	}
	// 离线路径直接追加 audit_logs 哈希链（不走 outbox：CLI 没有 worker，
	// 写 outbox 会让审计在库里一直缺席）。
	//
	// RBAC 第 3 轮 high：收敛该用户的 pending 审批也必须留痕——离线 reset
	// 与 HTTP 停用走同一套 rbacops 收敛，审计同口径为 approval.expired
	//（reason=rbac:user_revoked），因此这里是两行：
	// approval.expired + admin.offline_reset。
	if len(st.audits) != 2 {
		t.Fatalf("audit rows = %d, want 2 (approval.expired + admin.offline_reset): %+v", len(st.audits), st.audits)
	}
	var payload store.CreateAuditParams
	foundExpired := false
	for _, row := range st.audits {
		switch row.Action {
		case "approval.expired":
			foundExpired = true
			if row.ResourceID != "ap-1" || row.ActorType != "system" {
				t.Fatalf("approval.expired row = %+v", row)
			}
			var detail map[string]any
			_ = json.Unmarshal(row.Detail, &detail)
			if detail["reason"] != rbacops.NoteUserRevoked {
				t.Fatalf("approval.expired detail.reason = %v, want %s", detail["reason"], rbacops.NoteUserRevoked)
			}
		case ActionOfflineReset:
			payload = row
		}
	}
	if !foundExpired {
		t.Fatalf("approval.expired audit missing (离线收敛必须留痕): %+v", st.audits)
	}
	if payload.Action != ActionOfflineReset || payload.ActorType != "system" || payload.ResourceID != "user-1" {
		t.Fatalf("audit payload = %+v", payload)
	}
	if payload.Hash == "" || payload.PrevHash != audit.ZeroHash {
		t.Fatalf("audit row must carry hash chain fields: %+v", payload)
	}
	var detail map[string]any
	if err := json.Unmarshal(payload.Detail, &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail["reason"] != "admin locked out" || detail["host_user"] == "" {
		t.Fatalf("audit detail = %v", detail)
	}
	// 审计必须标明这次重置真的换了密码（键名避开敏感词，否则 Redact 整体
	// 打码）；且新密码明文不得落审计。
	if detail["credential_rotated"] != true {
		t.Fatalf("audit detail credential_rotated = %v, want true", detail["credential_rotated"])
	}
	if strings.Contains(string(payload.Detail), newPassword) {
		t.Fatal("audit detail must not contain the new password")
	}
}

// TestResetAdminOldPasswordStopsWorking：重置后旧密码不能再通过校验
// （缺陷 B 的核心断言——此前只置 must_change_password，旧哈希原样保留）。
func TestResetAdminOldPasswordStopsWorking(t *testing.T) {
	st := newFakeStore()
	oldHash, err := auth.HashPassword("old-password")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	st.users["admin"] = store.User{ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true, PasswordHash: oldHash}
	st.sessions["sess-1"] = store.Session{ID: "sess-1", UserID: "user-1"}

	now := time.Now().UTC()
	_, newPassword, err := ResetAdmin(context.Background(), st, "admin", "forgot password", now)
	if err != nil {
		t.Fatalf("ResetAdmin: %v", err)
	}
	if auth.VerifyPassword(st.users["admin"].PasswordHash, "old-password") {
		t.Fatal("old password must stop verifying after reset")
	}
	if !auth.VerifyPassword(st.users["admin"].PasswordHash, newPassword) {
		t.Fatal("new password must verify")
	}
	// 生成密码的强度：≥16 位且含大小写/数字/符号四类。
	if len(newPassword) < 16 {
		t.Fatalf("password length = %d, want >= 16", len(newPassword))
	}
	var hasLower, hasUpper, hasDigit, hasSymbol bool
	for _, r := range newPassword {
		switch {
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= '0' && r <= '9':
			hasDigit = true
		default:
			hasSymbol = true
		}
	}
	if !hasLower || !hasUpper || !hasDigit || !hasSymbol {
		t.Fatalf("password %q lacks required character classes", newPassword)
	}
}

func TestResetAdminUnknownUser(t *testing.T) {
	st := newFakeStore()
	if _, _, err := ResetAdmin(context.Background(), st, "ghost", "x", time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestResetAdminRejectsDisabledAndPendingInvite：停用账号与待邀请账号的重置
// 是死路（acceptReset 不置 enabled，拿到新密码也登录不了），必须明确拒绝并
// 给出出路（评审 medium：此前照常「成功」并打印新密码）。与 HTTP 侧重置
// 密码同一判定口径：停用且仍持有未使用邀请 → 提示重发邀请；停用且无邀请
// → 提示先启用；启用账号不受影响。
func TestResetAdminRejectsDisabledAndPendingInvite(t *testing.T) {
	now := time.Now().UTC()

	// 停用 + 仍有未使用邀请（含已过期）：提示走 aiops user invite 重发。
	st := newFakeStore()
	st.users["bob"] = store.User{ID: "user-1", Username: "bob", Role: store.RoleAuditor, Enabled: false, PasswordHash: "old-hash"}
	st.tokens["invite-old"] = store.UserToken{ID: "invite-old", Kind: store.UserTokenInvite,
		Username: "bob", ExpiresAt: now.Add(-time.Minute)}
	_, _, err := ResetAdmin(context.Background(), st, "bob", "x", now)
	if err == nil || !strings.Contains(err.Error(), "aiops user invite") {
		t.Fatalf("pending invite err = %v, want hint to resend the invitation", err)
	}
	// 拒绝不得改动任何状态。
	if st.users["bob"].PasswordHash != "old-hash" || len(st.audits) != 0 || len(st.sessions) != 0 {
		t.Fatalf("rejected reset changed state: user=%+v audits=%d sessions=%d",
			st.users["bob"], len(st.audits), len(st.sessions))
	}

	// 停用且无未使用邀请（曾激活后被停用）：提示先启用。
	st2 := newFakeStore()
	st2.users["carl"] = store.User{ID: "user-2", Username: "carl", Role: store.RoleOperator, Enabled: false, PasswordHash: "old-hash"}
	_, _, err = ResetAdmin(context.Background(), st2, "carl", "x", now)
	if err == nil || !strings.Contains(err.Error(), "enable") {
		t.Fatalf("disabled err = %v, want hint to enable the account first", err)
	}
	if st2.users["carl"].PasswordHash != "old-hash" || len(st2.audits) != 0 {
		t.Fatalf("rejected reset changed state: user=%+v audits=%d", st2.users["carl"], len(st2.audits))
	}
}

func TestBreakGlassApproveOnce(t *testing.T) {
	st := newFakeStore()
	st.approvals["ap-1"] = store.Approval{ID: "ap-1", Status: store.ApprovalPending, Source: "chat"}
	now := time.Now().UTC()

	ap, err := BreakGlassApprove(context.Background(), st, "ap-1", "single admin recovery", now)
	if err != nil {
		t.Fatalf("BreakGlassApprove: %v", err)
	}
	if ap.Status != store.ApprovalApproved || !ap.BreakGlass {
		t.Fatalf("approved = %+v", ap)
	}
	if _, err := BreakGlassApprove(context.Background(), st, "ap-1", "again", now); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("second break-glass = %v, want ErrConflict", err)
	}
	if len(st.audits) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(st.audits))
	}
	if st.audits[0].Action != ActionBreakGlass {
		t.Fatalf("action = %s", st.audits[0].Action)
	}
}

func TestBreakGlassRequiresReason(t *testing.T) {
	st := newFakeStore()
	st.approvals["ap-1"] = store.Approval{ID: "ap-1", Status: store.ApprovalPending}
	if _, err := BreakGlassApprove(context.Background(), st, "ap-1", "  ", time.Now()); err == nil {
		t.Fatal("missing reason must be rejected")
	}
}

// TestInviteUserCreatesDisabledUserAndToken：离线建号与 POST /api/users
// 同初始状态（未启用、待邀请），token 一次性且 delivered_channel=offline，
// 审计写 user.create（actor=system，带 host_user）。缺陷 A 的主用例。
func TestInviteUserCreatesDisabledUserAndToken(t *testing.T) {
	st := newFakeStore()
	svc := auth.NewService(st, auth.Config{Clock: func() time.Time {
		return time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	}})
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)

	res, err := InviteUser(context.Background(), st, svc, InviteParams{
		Username:    "bob",
		Email:       "bob@example.com",
		Role:        store.RoleOperator,
		DisplayName: "Bob",
		TTL:         30 * time.Minute,
		Reason:      "no smtp on host",
	}, now)
	if err != nil {
		t.Fatalf("InviteUser: %v", err)
	}
	if res.User.Enabled || res.User.Role != store.RoleOperator || res.User.Email != "bob@example.com" {
		t.Fatalf("created user = %+v", res.User)
	}
	// 建行密码是随机哈希：明文无处可寻，只能兑换邀请后才能登录。
	if res.User.PasswordHash == "" {
		t.Fatal("row must carry a random password hash")
	}
	if res.RawToken == "" {
		t.Fatal("raw token must be returned for terminal printing")
	}
	if res.Token.Kind != store.UserTokenInvite || res.Token.Username != "bob" ||
		res.Token.Role == nil || *res.Token.Role != store.RoleOperator {
		t.Fatalf("token = %+v", res.Token)
	}
	if res.Token.DeliveredChannel != "offline" {
		t.Fatalf("delivered_channel = %q, want offline", res.Token.DeliveredChannel)
	}
	if !res.ExpiresAt.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("expires_at = %s, want %s", res.ExpiresAt, now.Add(30*time.Minute))
	}
	if len(st.audits) != 1 {
		t.Fatalf("audit rows = %d, want 1: %+v", len(st.audits), st.audits)
	}
	row := st.audits[0]
	if row.Action != "user.create" || row.ActorType != "system" || row.ResourceID != res.User.ID {
		t.Fatalf("audit row = %+v", row)
	}
	var detail map[string]any
	if err := json.Unmarshal(row.Detail, &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail["username"] != "bob" || detail["role"] != string(store.RoleOperator) ||
		detail["invite_pending"] != true || detail["reason"] != "no smtp on host" ||
		detail["host_user"] == "" {
		t.Fatalf("audit detail = %v", detail)
	}
	if strings.Contains(string(row.Detail), res.RawToken) {
		t.Fatal("audit must not contain the raw invite token")
	}
}

// TestInviteUserRejectsDuplicateUsernameAndBadInput：用户名已存在返回
// ErrConflict；非法用户名/邮箱/角色/超长展示名/超限 TTL 拒绝且不落任何行。
func TestInviteUserRejectsDuplicateUsernameAndBadInput(t *testing.T) {
	st := newFakeStore()
	st.users["bob"] = store.User{ID: "user-1", Username: "bob", Enabled: true}
	svc := auth.NewService(st, auth.Config{})

	now := time.Now().UTC()
	if _, err := InviteUser(context.Background(), st, svc, InviteParams{
		Username: "bob", Email: "bob@example.com", Role: store.RoleAuditor,
		TTL: 30 * time.Minute, Reason: "x",
	}, now); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate username err = %v, want ErrConflict", err)
	}
	cases := []InviteParams{
		{Username: "Bad", Email: "b@e.co", Role: store.RoleAuditor, TTL: 30 * time.Minute, Reason: "x"},
		{Username: "ok", Email: "no-email", Role: store.RoleAuditor, TTL: 30 * time.Minute, Reason: "x"},
		{Username: "ok", Email: "b@e.co", Role: "root", TTL: 30 * time.Minute, Reason: "x"},
		{Username: "ok", Email: "b@e.co", Role: store.RoleAuditor, DisplayName: strings.Repeat("长", 101), TTL: 30 * time.Minute, Reason: "x"},
		{Username: "ok", Email: "b@e.co", Role: store.RoleAuditor, TTL: 25 * time.Hour, Reason: "x"},
		{Username: "ok", Email: "b@e.co", Role: store.RoleAuditor, TTL: 30 * time.Minute, Reason: "  "},
	}
	for _, p := range cases {
		if _, err := InviteUser(context.Background(), st, svc, p, now); err == nil {
			t.Fatalf("InviteUser %+v must be rejected", p)
		}
	}
	if len(st.users) != 1 || len(st.tokens) != 0 || len(st.audits) != 0 {
		t.Fatalf("rejected invites must not touch state: users=%d tokens=%d audits=%d",
			len(st.users), len(st.tokens), len(st.audits))
	}
}

// anchorStore 提供升序审计扫描（anchor 导出用）。
type anchorStore struct {
	store.Store
	rows []store.AuditLog
}

func (a *anchorStore) AuditLogs() store.AuditStore { return anchorAudit{s: a} }

type anchorAudit struct {
	store.AuditStore
	s *anchorStore
}

func (a anchorAudit) LastHash(context.Context) (string, error) { return "", nil }

func (a anchorAudit) ListAuditAsc(_ context.Context, afterID int64, limit int) ([]store.AuditLog, error) {
	out := make([]store.AuditLog, 0, limit)
	for _, row := range a.s.rows {
		if row.ID <= afterID {
			continue
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func TestExportAnchorHead(t *testing.T) {
	st := &anchorStore{rows: []store.AuditLog{
		{ID: 1, Hash: "h1"},
		{ID: 2, Hash: "h2", LegacyHash: true},
		{ID: 3, Hash: "h3"},
	}}
	rec, err := ExportAnchor(context.Background(), st)
	if err != nil {
		t.Fatalf("ExportAnchor: %v", err)
	}
	if rec.HeadID != 3 || rec.HeadHash != "h3" || rec.Rows != 3 || rec.Legacy != 1 {
		t.Fatalf("anchor = %+v", rec)
	}
}

func TestWriteAnchorAppendsAndRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	out := dir + "/anchor.jsonl"
	if err := WriteAnchor(out, AnchorRecord{HeadID: 1, HeadHash: "h1", Rows: 1}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := WriteAnchor(out, AnchorRecord{HeadID: 2, HeadHash: "h2", Rows: 2}); err != nil {
		t.Fatalf("append: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2 (append-only)", len(lines))
	}
	var rec AnchorRecord
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.HeadID != 2 {
		t.Fatalf("second record = %+v", rec)
	}
	// 符号链接拒绝写入：避免被引导覆盖任意文件。
	link := dir + "/link.jsonl"
	if err := os.Symlink(out, link); err != nil {
		t.Fatal(err)
	}
	if err := WriteAnchor(link, AnchorRecord{HeadID: 3}); err == nil {
		t.Fatal("writing through a symlink must be rejected")
	}
}

// TestBreakGlassApproveRejectsNonChatSource：break-glass 只批准 source=chat
// 的 pending 审批——离线批准只改状态不执行命令，对 console/batch/policy/
// terminal 来源放行会让管理员看到「已批准」但什么都没发生（契约 12.3 第
// 25 条）。拒绝不落任何行。
func TestBreakGlassApproveRejectsNonChatSource(t *testing.T) {
	for _, source := range []string{"console", "batch", "policy", "terminal"} {
		st := newFakeStore()
		st.approvals["ap-1"] = store.Approval{ID: "ap-1", Status: store.ApprovalPending, Source: source}
		_, err := BreakGlassApprove(context.Background(), st, "ap-1", "recover", time.Now())
		if !errors.Is(err, ErrBreakGlassSource) {
			t.Fatalf("source %s err = %v, want ErrBreakGlassSource", source, err)
		}
		// 审批保持 pending，不写审计。
		if st.approvals["ap-1"].Status != store.ApprovalPending {
			t.Fatalf("source %s approval changed: %+v", source, st.approvals["ap-1"])
		}
		if len(st.audits) != 0 {
			t.Fatalf("source %s must not write audits: %+v", source, st.audits)
		}
	}
}

// TestRevokeAllSessions：删除全部登录会话并写 sessions.revoked_all 审计
// （数据库从备份恢复后的收敛手段），缺 reason 拒绝。
func TestRevokeAllSessions(t *testing.T) {
	st := newFakeStore()
	seedUser(st, "user-1", "admin")
	st.users["bob"] = store.User{ID: "user-2", Username: "bob", Role: store.RoleAuditor, Enabled: true}
	st.sessions["sess-bob"] = store.Session{ID: "sess-bob", UserID: "user-2"}

	if _, err := RevokeAllSessions(context.Background(), st, "  ", time.Now()); err == nil {
		t.Fatal("missing reason must be rejected")
	}

	n, err := RevokeAllSessions(context.Background(), st, "restored from backup", time.Now())
	if err != nil {
		t.Fatalf("RevokeAllSessions: %v", err)
	}
	if n != 3 || len(st.sessions) != 0 {
		t.Fatalf("deleted = %d, left = %d, want 3/0", n, len(st.sessions))
	}
	if len(st.audits) != 1 {
		t.Fatalf("audit rows = %d, want 1: %+v", len(st.audits), st.audits)
	}
	row := st.audits[0]
	if row.Action != ActionSessionsRevokedAll || row.ActorType != "system" || row.ResourceType != "system" {
		t.Fatalf("audit row = %+v", row)
	}
	var detail map[string]any
	if err := json.Unmarshal(row.Detail, &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail["reason"] != "restored from backup" || detail["sessions_revoked"] != float64(3) ||
		detail["host_user"] == "" {
		t.Fatalf("audit detail = %v", detail)
	}

	// 幂等：第二次删除 0 个会话仍写审计（收敛动作如实留痕）。
	n, err = RevokeAllSessions(context.Background(), st, "again", time.Now())
	if err != nil || n != 0 {
		t.Fatalf("second revoke = %d, %v", n, err)
	}
	if len(st.audits) != 2 {
		t.Fatalf("audit rows after second = %d, want 2", len(st.audits))
	}
}

// TestInviteUserRescuesPendingSameUsername：同名待邀请账号（未启用且仍持有
// 未使用邀请）被重新签发：旧邀请作废、邮箱/角色同步、写 user.invite_resent
// 审计（不落邮箱明文）；已激活或无未使用邀请仍拒绝。
func TestInviteUserRescuesPendingSameUsername(t *testing.T) {
	st := newFakeStore()
	svc := auth.NewService(st, auth.Config{Clock: func() time.Time {
		return time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	}})
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)

	// 待邀请账号：未启用 + 一条已过期的未使用邀请。
	st.users["bob"] = store.User{ID: "user-1", Username: "bob", Role: store.RoleAuditor,
		Enabled: false, Email: "bob@example.com", DisplayName: "旧展示名"}
	st.tokens["token-old"] = store.UserToken{ID: "token-old", Kind: store.UserTokenInvite,
		Username: "bob", Email: "bob@example.com",
		ExpiresAt: now.Add(-time.Minute), DeliveredChannel: "offline"}

	res, err := InviteUser(context.Background(), st, svc, InviteParams{
		Username: "bob", Email: "bob.new@example.com", Role: store.RoleOperator,
		DisplayName: "新展示名", TTL: 30 * time.Minute, Reason: "expired link, no smtp",
	}, now)
	if err != nil {
		t.Fatalf("InviteUser rescue: %v", err)
	}
	if !res.Resent {
		t.Fatal("rescue must be reported as a reissue")
	}
	if res.User.ID != "user-1" || res.User.Enabled || res.User.Email != "bob.new@example.com" ||
		res.User.Role != store.RoleOperator || res.User.DisplayName != "新展示名" {
		t.Fatalf("rescued user = %+v", res.User)
	}
	if res.RawToken == "" || res.Token.DeliveredChannel != "offline" {
		t.Fatalf("new token = %+v raw=%q", res.Token, res.RawToken)
	}
	// 旧邀请已作废，未使用的邀请恰好只剩新签发的一条。
	if st.tokens["token-old"].UsedAt == nil {
		t.Fatal("old invite was not revoked")
	}
	unused := 0
	for _, tk := range st.tokens {
		if tk.UsedAt == nil {
			unused++
		}
	}
	if unused != 1 {
		t.Fatalf("unused invites = %d, want 1 (tokens=%+v)", unused, st.tokens)
	}
	if len(st.audits) != 1 {
		t.Fatalf("audit rows = %d, want 1: %+v", len(st.audits), st.audits)
	}
	row := st.audits[0]
	if row.Action != "user.invite_resent" || row.ActorType != "system" || row.ResourceID != "user-1" {
		t.Fatalf("audit row = %+v", row)
	}
	var detail map[string]any
	if err := json.Unmarshal(row.Detail, &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail["invite_pending"] != true || detail["email_changed"] != true ||
		detail["role"] != string(store.RoleOperator) || detail["reason"] != "expired link, no smtp" {
		t.Fatalf("audit detail = %v", detail)
	}
	// 救回把角色 auditor → operator，与 user.update 对齐记录变更前后角色
	//（评审 low：只写新角色无法回答「这个账号原来是什么」）。
	if detail["from_role"] != string(store.RoleAuditor) || detail["to_role"] != string(store.RoleOperator) {
		t.Fatalf("role change fields = %v / %v, want auditor → operator",
			detail["from_role"], detail["to_role"])
	}
	if strings.Contains(string(row.Detail), "bob.new@example.com") ||
		strings.Contains(string(row.Detail), "bob@example.com") {
		t.Fatalf("audit detail leaked plaintext email: %s", row.Detail)
	}
}

// TestInviteUserRejectsStaleUsernameStates：已激活账号、以及未启用但已没有
// 未使用邀请的账号，都不能被离线救回。
func TestInviteUserRejectsStaleUsernameStates(t *testing.T) {
	svc := auth.NewService(newFakeStore(), auth.Config{})
	now := time.Now().UTC()

	// 已激活。
	st := newFakeStore()
	st.users["bob"] = store.User{ID: "user-1", Username: "bob", Enabled: true}
	if _, err := InviteUser(context.Background(), st, svc, InviteParams{
		Username: "bob", Email: "b@e.co", Role: store.RoleAuditor, TTL: 30 * time.Minute, Reason: "x",
	}, now); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("enabled account err = %v, want ErrConflict", err)
	}

	// 未启用但没有未使用邀请（曾激活后被停用）。
	st2 := newFakeStore()
	st2.users["bob"] = store.User{ID: "user-2", Username: "bob", Enabled: false}
	if _, err := InviteUser(context.Background(), st2, svc, InviteParams{
		Username: "bob", Email: "b@e.co", Role: store.RoleAuditor, TTL: 30 * time.Minute, Reason: "x",
	}, now); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("disabled without unused invite err = %v, want ErrConflict", err)
	}
	if len(st2.tokens) != 0 || len(st2.audits) != 0 {
		t.Fatalf("rejected rescue must not touch state: tokens=%d audits=%d",
			len(st2.tokens), len(st2.audits))
	}
}

// TestInviteUserRescueKeepsRoleFieldsOutWhenUnchanged：救回时角色实际没变
// 不写 from_role/to_role（与 user.update 的「只写实际变化」口径一致）。
func TestInviteUserRescueKeepsRoleFieldsOutWhenUnchanged(t *testing.T) {
	st := newFakeStore()
	svc := auth.NewService(st, auth.Config{})
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	st.users["bob"] = store.User{ID: "user-1", Username: "bob", Role: store.RoleAuditor,
		Enabled: false, Email: "bob@example.com"}
	st.tokens["token-old"] = store.UserToken{ID: "token-old", Kind: store.UserTokenInvite,
		Username: "bob", Email: "bob@example.com", ExpiresAt: now.Add(-time.Minute)}

	res, err := InviteUser(context.Background(), st, svc, InviteParams{
		Username: "bob", Email: "bob@example.com", Role: store.RoleAuditor,
		TTL: 30 * time.Minute, Reason: "resend",
	}, now)
	if err != nil {
		t.Fatalf("InviteUser: %v", err)
	}
	if !res.Resent {
		t.Fatal("rescue must be reported as a reissue")
	}
	var detail map[string]any
	if err := json.Unmarshal(st.audits[0].Detail, &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if _, exists := detail["from_role"]; exists {
		t.Fatalf("unchanged role must not carry from_role: %v", detail)
	}
	if _, exists := detail["to_role"]; exists {
		t.Fatalf("unchanged role must not carry to_role: %v", detail)
	}
}
