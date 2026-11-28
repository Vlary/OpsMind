// rbac_grant_persistent_test.go 覆盖 00017：终端/RDP 授权从「单次消费」
// 改为「批准一次永久可用直到撤销」后的核心安全性质——
//
//  1. 永久授权可重复开会话（grant_expires_at=NULL 不被消费）；
//  2. 撤销后开会话 403（fail-closed），管理员撤销写 terminal.grant_revoked；
//  3. 别人的授权不能用（授权绑定用户，不能转让）；
//  4. 申请理由 reason 必填且 1..500 字（trim 后）；
//  5. 降级模式下持有永久授权开会话仍 409（fail-closed）；
//  6. 撤销即时关闭该授权建立的活动会话；
//  7. 跨类型撤销 404 且不写审计。
package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"aiops/internal/store"
)

// permanentGrant 注入一条已批准的「永久」term grant（00017：新批准的授权
// grant_expires_at=NULL，批准后永久可用直到撤销），请求人为 admin。
func (e *termTestEnv) permanentGrant(t *testing.T, serverID, kind string) string {
	t.Helper()
	id := uuid.NewString()
	now := time.Now().UTC()
	holder := serverID
	e.st.mu.Lock()
	e.st.approvals[id] = store.Approval{
		ID: id, Source: "terminal", ServerID: &holder, ServerName: "mem-server",
		Status: store.ApprovalApproved, RequestedBy: "user-1",
		GrantKind: &kind, RequestedAt: now, ExpiresAt: now.Add(30 * time.Minute),
	}
	e.st.mu.Unlock()
	return id
}

// TestTerminalGrantPermanentAndRevocation：永久授权可重复开会话；管理员
// 撤销后 403、重复撤销 404、撤销写 terminal.grant_revoked 审计（含
// revoked_by）；普通用户（operator，无 user:write）撤销 403。
func TestTerminalGrantPermanentAndRevocation(t *testing.T) {
	env := newTermTestEnv(t)
	serverID := env.createServer(t, "linux", store.AuthMethodPassword)
	grantID := env.permanentGrant(t, serverID, "term")

	open := func() string {
		t.Helper()
		rec := env.do(http.MethodPost, "/api/term/sessions", `{"server_id":"`+serverID+`"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("open session = %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Session store.TerminalSession `json:"session"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Session.ID
	}

	// 永久授权第一次开会话 → 201，会话行记录授权 id。
	first := open()
	stored, err := env.st.TerminalSessions().Get(context.Background(), first)
	if err != nil || stored.GrantID != grantID {
		t.Fatalf("session grant_id = %q, %v; want %q", stored.GrantID, err, grantID)
	}
	// 关闭第一条后再次开会话 → 仍 201（不再单次消费）。
	if _, err := env.st.TerminalSessions().Close(context.Background(), store.CloseInteractiveSessionParams{
		ID: first, Reason: "client_closed", EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("close session: %v", err)
	}
	second := open()
	if second == first {
		t.Fatal("second session must be a new row")
	}
	if _, err := env.st.TerminalSessions().Close(context.Background(), store.CloseInteractiveSessionParams{
		ID: second, Reason: "client_closed", EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("close session: %v", err)
	}

	// 非管理员撤销 → 403（user:write 路由守卫，operator 不可治理授权）。
	env.st.mu.Lock()
	env.st.users["operator1"] = store.User{
		ID: "user-op", Username: "operator1", PasswordHash: getAdminHash(),
		Role: store.RoleOperator, Enabled: true, CreatedAt: time.Now().UTC(),
	}
	env.st.mu.Unlock()
	opCookie := loginUser(t, env.router, "operator1")
	rec := doAsCookie(env.router, opCookie, http.MethodDelete, "/api/term/grants/"+grantID, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("operator revoke = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// 管理员撤销 → 204。
	rec = env.do(http.MethodDelete, "/api/term/grants/"+grantID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admin revoke = %d %s, want 204", rec.Code, rec.Body.String())
	}

	// 撤销后开会话 → 403 TERMINAL_APPROVAL_REQUIRED（fail-closed）。
	rec = env.do(http.MethodPost, "/api/term/sessions", `{"server_id":"`+serverID+`"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "TERMINAL_APPROVAL_REQUIRED") {
		t.Fatalf("session after revoke = %d %s", rec.Code, rec.Body.String())
	}

	// 授权列表不再包含已撤销条目（撤销是即时生效的唯一事实源）。
	rec = env.do(http.MethodGet, "/api/term/grants", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list grants = %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Items []store.Approval `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	for _, it := range page.Items {
		if it.ID == grantID {
			t.Fatalf("revoked grant %s still listed", grantID)
		}
	}

	// 撤销审计：terminal.grant_revoked 与撤销同事务（outbox），detail 带
	// revoked_by/revoked_at（谁、何时、撤了哪条）。
	if n := outboxActionForTerm(t, env, "terminal.grant_revoked", grantID); n != 1 {
		t.Fatalf("terminal.grant_revoked rows for %s = %d, want 1", grantID, n)
	}
	env.st.mu.Lock()
	var detail map[string]any
	for _, entry := range env.st.outbox {
		var payload store.CreateAuditParams
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			env.st.mu.Unlock()
			t.Fatalf("outbox payload: %v", err)
		}
		if payload.Action != "terminal.grant_revoked" || payload.ResourceID != grantID {
			continue
		}
		if err := json.Unmarshal(payload.Detail, &detail); err != nil {
			env.st.mu.Unlock()
			t.Fatalf("detail: %v", err)
		}
	}
	env.st.mu.Unlock()
	if detail == nil {
		t.Fatal("terminal.grant_revoked payload not found in outbox")
	}
	if detail["revoked_by"] != "user-1" {
		t.Fatalf("detail.revoked_by = %v, want user-1", detail["revoked_by"])
	}
	if detail["grant_kind"] != "term" {
		t.Fatalf("detail.grant_kind = %v, want term", detail["grant_kind"])
	}
	if at, _ := detail["revoked_at"].(string); at == "" {
		t.Fatalf("detail.revoked_at missing: %v", detail)
	}

	// 重复撤销同一授权 → 404（幂等拒绝，不重复写审计）。
	rec = env.do(http.MethodDelete, "/api/term/grants/"+grantID, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second revoke = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if n := outboxActionForTerm(t, env, "terminal.grant_revoked", grantID); n != 1 {
		t.Fatalf("duplicate revoke wrote extra audit rows: %d", n)
	}
}

// outboxActionForTerm 是 rbac_revoke_test.go outboxActionFor 的本地别名
// （避免跨文件 helper 演化耦合），按 action+resource_id 统计 outbox 行数。
func outboxActionForTerm(t *testing.T, env *termTestEnv, action, resourceID string) int {
	t.Helper()
	env.st.mu.Lock()
	defer env.st.mu.Unlock()
	n := 0
	for _, entry := range env.st.outbox {
		var payload store.CreateAuditParams
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatalf("outbox payload: %v", err)
		}
		if payload.Action == action && payload.ResourceID == resourceID {
			n++
		}
	}
	return n
}

// TestTerminalGrantNotUsableByOtherUser：授权绑定「用户+服务器+类型」，
// 不能转让——user-2 的已批准授权对 user-1 的会话请求不可见（403）。
func TestTerminalGrantNotUsableByOtherUser(t *testing.T) {
	env := newTermTestEnv(t)
	serverID := env.createServer(t, "linux", store.AuthMethodPassword)

	// user-2（admin）名下的永久授权。
	env.st.mu.Lock()
	env.st.users["admin2"] = store.User{
		ID: "user-2", Username: "admin2", PasswordHash: getAdminHash(),
		Role: store.RoleAdmin, Enabled: true, CreatedAt: time.Now().UTC(),
	}
	env.st.mu.Unlock()
	otherID := uuid.NewString()
	now := time.Now().UTC()
	holder := serverID
	kind := "term"
	env.st.mu.Lock()
	env.st.approvals[otherID] = store.Approval{
		ID: otherID, Source: "terminal", ServerID: &holder, ServerName: "mem-server",
		Status: store.ApprovalApproved, RequestedBy: "user-2",
		GrantKind: &kind, RequestedAt: now, ExpiresAt: now.Add(30 * time.Minute),
	}
	env.st.mu.Unlock()

	// user-1（env.cookie）开会话：查找限定 requested_by=本人 → 403。
	rec := env.do(http.MethodPost, "/api/term/sessions", `{"server_id":"`+serverID+`"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "TERMINAL_APPROVAL_REQUIRED") {
		t.Fatalf("other user's grant usable = %d %s", rec.Code, rec.Body.String())
	}

	// 显式指定他人 grant_id（旧前端路径）同样 403：归属校验不变。
	rec = env.do(http.MethodPost, "/api/term/sessions",
		`{"server_id":"`+serverID+`","grant_id":"`+otherID+`"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "TERMINAL_APPROVAL_REQUIRED") {
		t.Fatalf("explicit foreign grant_id = %d %s", rec.Code, rec.Body.String())
	}

	// user-2 本人可用（对照：同一台服务器、同一类授权）。
	admin2 := loginUser(t, env.router, "admin2")
	rec = doAsCookie(env.router, admin2, http.MethodPost, "/api/term/sessions",
		`{"server_id":"`+serverID+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner session = %d %s", rec.Code, rec.Body.String())
	}
}

// TestTerminalGrantReasonValidation：申请理由必填（去掉首尾空白后非空）且
// 上限 500 字；合法理由写入审批记录。严格绑定风格保持（多传字段 400）。
func TestTerminalGrantReasonValidation(t *testing.T) {
	env := newTermTestEnv(t)
	serverID := env.createServer(t, "linux", store.AuthMethodPassword)

	// 缺 reason → 400。
	rec := env.do(http.MethodPost, "/api/term/grants", `{"server_id":"`+serverID+`"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "VALIDATION_FAILED") {
		t.Fatalf("missing reason = %d %s", rec.Code, rec.Body.String())
	}
	// 纯空白 reason（trim 后为空）→ 400。
	rec = env.do(http.MethodPost, "/api/term/grants", `{"server_id":"`+serverID+`","reason":"   "}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("blank reason = %d %s", rec.Code, rec.Body.String())
	}
	// 501 字 → 400；500 字 → 202 且理由按 trim 后落审批记录。
	long := strings.Repeat("字", grantReasonMax+1)
	rec = env.do(http.MethodPost, "/api/term/grants", `{"server_id":"`+serverID+`","reason":"`+long+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong reason = %d %s, want 400", rec.Code, rec.Body.String())
	}
	ok := strings.Repeat("字", grantReasonMax)
	rec = env.do(http.MethodPost, "/api/term/grants",
		`{"server_id":"`+serverID+`","reason":"  `+ok+`  "}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("500-char reason = %d %s, want 202", rec.Code, rec.Body.String())
	}
	var created struct {
		Approval store.Approval `json:"approval"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Approval.Reason != ok {
		t.Fatalf("reason len = %d, want trimmed 500 chars", len(created.Approval.Reason))
	}
	// 未知的额外字段 → 400（严格绑定风格保持）。
	rec = env.do(http.MethodPost, "/api/term/grants",
		`{"server_id":"`+serverID+`","reason":"r","grant_id":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %s, want 400", rec.Code, rec.Body.String())
	}
}

// disableSecondAdminForTerm 直接把预置第二管理员置 disabled（构造「只有
// admin 一个可审批账号」的降级形态；termTestEnv 不是 *testEnv，不能复用
// disableUserForTest）。
func disableSecondAdminForTerm(t *testing.T, env *termTestEnv) {
	t.Helper()
	env.st.mu.Lock()
	defer env.st.mu.Unlock()
	u, ok := env.st.users[testSecondAdminUsername]
	if !ok {
		t.Fatalf("user %q not found", testSecondAdminUsername)
	}
	u.Enabled = false
	env.st.users[testSecondAdminUsername] = u
}

// TestDegradedModeBlockedSessionEvenWithGrant：补 TestSingleAdminDegradedMode
// 注释声称但未覆盖的路径——持有永久授权时，降级模式（可审批账号 <= 1）下
// 开终端会话仍 409 NO_SECOND_APPROVER（fail-closed：授权不能绕过第二人门）。
func TestDegradedModeBlockedSessionEvenWithGrant(t *testing.T) {
	env := newTermTestEnv(t)
	disableSecondAdminForTerm(t, env)
	serverID := env.createServer(t, "linux", store.AuthMethodPassword)
	env.permanentGrant(t, serverID, "term")

	rec := env.do(http.MethodPost, "/api/term/sessions", `{"server_id":"`+serverID+`"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("session with permanent grant in degraded mode = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if code, _ := errorBody(t, rec); code != "NO_SECOND_APPROVER" {
		t.Fatalf("code = %s, want NO_SECOND_APPROVER", code)
	}
}

// TestRevokeGrantClosesSessions：撤销即时生效——撤销事务提交后，由该授权
// 建立的活动终端会话（此处为已建行、未 Attach 的会话）被关闭
// （ended_reason=grant_revoked）。
func TestRevokeGrantClosesSessions(t *testing.T) {
	env := newTermTestEnv(t)
	serverID := env.createServer(t, "linux", store.AuthMethodPassword)
	grantID := env.permanentGrant(t, serverID, "term")

	rec := env.do(http.MethodPost, "/api/term/sessions", `{"server_id":"`+serverID+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("open session = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Session store.TerminalSession `json:"session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}

	rec = env.do(http.MethodDelete, "/api/term/grants/"+grantID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s, want 204", rec.Code, rec.Body.String())
	}
	stored, err := env.st.TerminalSessions().Get(context.Background(), out.Session.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if stored.Status != store.SessionClosed || stored.EndedReason != "grant_revoked" {
		t.Fatalf("session after revoke = %s/%s, want closed/grant_revoked（撤销须断开会话）",
			stored.Status, stored.EndedReason)
	}
}

// TestCrossKindRevokeIsNotFoundAndUnaudited：term 端点撤销 rdp 授权（跨类型）
// 必须 404 且不写 terminal.grant_revoked 审计（撤销只发生在授权行声明的
// 类型上）；rdp 端点随后撤销同一授权正常 204——404 未对行产生任何副作用。
func TestCrossKindRevokeIsNotFoundAndUnaudited(t *testing.T) {
	env := newTermTestEnv(t)
	serverID := env.createServer(t, "linux", store.AuthMethodPassword)
	grantID := env.permanentGrant(t, serverID, "rdp")

	rec := env.do(http.MethodDelete, "/api/term/grants/"+grantID, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-kind revoke = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if n := outboxActionForTerm(t, env, "terminal.grant_revoked", grantID); n != 0 {
		t.Fatalf("cross-kind revoke wrote %d audit rows, want 0", n)
	}

	// 对照：正确端点撤销成功（且此前 404 未写审计、未改行）。
	rec = env.do(http.MethodDelete, "/api/rdp/grants/"+grantID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("kind-matched revoke = %d %s, want 204", rec.Code, rec.Body.String())
	}
	if n := outboxActionForTerm(t, env, "terminal.grant_revoked", grantID); n != 1 {
		t.Fatalf("grant_revoked rows for %s = %d, want 1", grantID, n)
	}
}
