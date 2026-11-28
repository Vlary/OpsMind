// auth_login_audit_test.go 覆盖登录/兑换路径的加固（契约 12.5/12.6）：
//
//   - 受邀者从与创建者相同的 IP 登录 → 写 auth.login_same_ip_as_creator
//     warning 审计（只告警不阻断）；
//   - 创建者同 IP 兑换被拒 → 写 auth.invite_redeem_self_rejected 留痕；
//   - 兑换/改密的新密码强度策略 → 400 带中文原因。
package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aiops/internal/store"
)

// rawLoginFrom 不带会话 Cookie、以指定源 IP 登录，返回响应记录器。
func rawLoginFrom(env *testEnv, username, password, remoteAddr string) (int, string) {
	body := fmt.Sprintf(`{"username":%q,"password":%q}`, username, password)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", testOrigin)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// auditRowsFor 返回指定 action 的全部审计明细（带锁拷贝，先 Flush）。
func auditRowsFor(t *testing.T, env *testEnv, action string) []map[string]any {
	t.Helper()
	if err := flushAudit(env); err != nil {
		t.Fatal(err)
	}
	env.st.mu.Lock()
	defer env.st.mu.Unlock()
	var out []map[string]any
	for i := range env.st.auditLogs {
		if env.st.auditLogs[i].Action != action {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal(env.st.auditLogs[i].Detail, &detail); err != nil {
			t.Fatalf("detail: %v", err)
		}
		out = append(out, detail)
	}
	return out
}

// inviteUserViaAPI 经 POST /api/users 以指定创建者 IP 建号，返回受邀者。
func inviteUserViaAPI(t *testing.T, env *testEnv, d *captureDeliverer, username, creatorAddr string) {
	t.Helper()
	body := fmt.Sprintf(`{"username":%q,"email":%q,"role":"auditor"}`, username, username+"@example.com")
	rec := doAs(env, http.MethodPost, "/api/users", body, env.cookie, creatorAddr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s = %d body = %s", username, rec.Code, rec.Body.String())
	}
}

// TestLoginSameIPAsCreatorWarning：受邀者兑换后从与创建者相同的 IP 登录必须
// 写 warning 审计（此前契约写了这条但代码里不存在）；不同 IP 登录不写。
func TestLoginSameIPAsCreatorWarning(t *testing.T) {
	env := newTestEnv(t)
	d := &captureDeliverer{}
	env.authSvc.SetDeliverer(d)

	inviteUserViaAPI(t, env, d, "carol", "203.0.113.9:1234")
	// 从其他 IP 兑换（创建者 IP 兑换会被 SELF_REDEEM 拒绝）。
	body := fmt.Sprintf(`{"token":%q,"new_password":"carol-pass-42"}`, d.token)
	if rec := doAs(env, http.MethodPost, "/api/auth/invite/accept", body, "", "198.51.100.7:1234"); rec.Code != http.StatusNoContent {
		t.Fatalf("accept = %d body = %s", rec.Code, rec.Body.String())
	}

	// 从创建者相同 IP 登录 → 告警一条。
	if code, body := rawLoginFrom(env, "carol", "carol-pass-42", "203.0.113.9:1234"); code != http.StatusOK {
		t.Fatalf("same-ip login = %d body = %s", code, body)
	}
	rows := auditRowsFor(t, env, "auth.login_same_ip_as_creator")
	if len(rows) != 1 {
		t.Fatalf("auth.login_same_ip_as_creator rows = %d, want 1", len(rows))
	}
	if rows[0]["user_id"] == "" || rows[0]["ip"] != "203.0.113.9" {
		t.Fatalf("detail = %v, want user_id and ip", rows[0])
	}

	// 从其他 IP 登录 → 不再告警。
	if code, body := rawLoginFrom(env, "carol", "carol-pass-42", "198.51.100.7:1234"); code != http.StatusOK {
		t.Fatalf("other-ip login = %d body = %s", code, body)
	}
	if rows := auditRowsFor(t, env, "auth.login_same_ip_as_creator"); len(rows) != 1 {
		t.Fatalf("same-ip warning rows = %d, want still 1", len(rows))
	}
}

// TestInviteSelfRedeemRejectedWritesAudit：被拒的创建者同 IP 兑换必须留痕
// （此前只返回 403 不写审计），明细含目标用户标识与 IP、不含令牌。
func TestInviteSelfRedeemRejectedWritesAudit(t *testing.T) {
	env := newTestEnv(t)
	d := &captureDeliverer{}
	env.authSvc.SetDeliverer(d)

	inviteUserViaAPI(t, env, d, "carol2", "203.0.113.9:1234")
	body := fmt.Sprintf(`{"token":%q,"new_password":"carol-pass-42"}`, d.token)
	rec := doAs(env, http.MethodPost, "/api/auth/invite/accept", body, "", "203.0.113.9:1234")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self redeem = %d body = %s", rec.Code, rec.Body.String())
	}
	if code, _ := errorBody(t, rec); code != "SELF_REDEEM_FORBIDDEN" {
		t.Fatalf("code = %s, want SELF_REDEEM_FORBIDDEN", code)
	}

	rows := auditRowsFor(t, env, "auth.invite_redeem_self_rejected")
	if len(rows) != 1 {
		t.Fatalf("auth.invite_redeem_self_rejected rows = %d, want 1", len(rows))
	}
	if rows[0]["username"] != "carol2" || rows[0]["ip"] != "203.0.113.9" {
		t.Fatalf("detail = %v, want username and ip", rows[0])
	}
	// 审计不得落令牌明文。
	env.st.mu.Lock()
	defer env.st.mu.Unlock()
	for i := range env.st.auditLogs {
		if env.st.auditLogs[i].Action == "auth.invite_redeem_self_rejected" &&
			strings.Contains(string(env.st.auditLogs[i].Detail), d.token) {
			t.Fatal("audit detail leaked the raw token")
		}
	}
}

// TestAcceptInviteRejectsWeakPassword：兑换入口强制强度策略，400 带中文
// 原因；token 未被消费，随后可用强密码兑换成功。
func TestAcceptInviteRejectsWeakPassword(t *testing.T) {
	env := newTestEnv(t)
	d := &captureDeliverer{}
	env.authSvc.SetDeliverer(d)

	inviteUserViaAPI(t, env, d, "dave", "203.0.113.9:1234")
	weak := fmt.Sprintf(`{"token":%q,"new_password":"short"}`, d.token)
	rec := doAs(env, http.MethodPost, "/api/auth/invite/accept", weak, "", "198.51.100.7:1234")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("weak password = %d body = %s", rec.Code, rec.Body.String())
	}
	code, message := errorBody(t, rec)
	if code != "VALIDATION_FAILED" {
		t.Fatalf("code = %s, want VALIDATION_FAILED", code)
	}
	if !strings.Contains(message, "12") {
		t.Fatalf("message = %q, want the concrete Chinese reason", message)
	}

	// token 仍在：强密码兑换成功。
	strong := fmt.Sprintf(`{"token":%q,"new_password":"dave-pass-42"}`, d.token)
	if rec := doAs(env, http.MethodPost, "/api/auth/invite/accept", strong, "", "198.51.100.7:1234"); rec.Code != http.StatusNoContent {
		t.Fatalf("accept after weak rejection = %d body = %s", rec.Code, rec.Body.String())
	}
	if code, body := rawLoginFrom(env, "dave", "dave-pass-42", "198.51.100.7:1234"); code != http.StatusOK {
		t.Fatalf("login = %d body = %s", code, body)
	}
}

// TestResetSelfRedeemRejectedWritesAudit：创建者同 IP 兑换的留痕同样覆盖
// reset 令牌（此前只测了邀请令牌）。管理员从自己的 IP 对 operator 发起
// 密码重置（reset 行的 creator_ip 即该 IP），同 IP 兑换必须 403 并写
// auth.invite_redeem_self_rejected——重置链接可能仍被发起者持有，同一信号。
func TestResetSelfRedeemRejectedWritesAudit(t *testing.T) {
	env := newTestEnv(t)
	d := &captureDeliverer{}
	env.authSvc.SetDeliverer(d)
	target := addTestUser(t, env, "erin", "erin-pw", store.RoleOperator, true)

	// 管理员从 203.0.113.9 发起重置（creator_ip 记为该 IP）。
	rec := doAs(env, http.MethodPost, "/api/users/"+target.ID+"/password", "", env.cookie, "203.0.113.9:1234")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("reset = %d body = %s", rec.Code, rec.Body.String())
	}
	if d.kind != store.UserTokenReset {
		t.Fatalf("token kind = %s, want reset", d.kind)
	}

	// 同一 IP 兑换 reset token → 403 + 留痕。
	body := fmt.Sprintf(`{"token":%q,"new_password":"erin-pass-42"}`, d.token)
	rec = doAs(env, http.MethodPost, "/api/auth/invite/accept", body, "", "203.0.113.9:1234")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self redeem reset = %d body = %s", rec.Code, rec.Body.String())
	}
	rows := auditRowsFor(t, env, "auth.invite_redeem_self_rejected")
	if len(rows) != 1 {
		t.Fatalf("auth.invite_redeem_self_rejected rows = %d, want 1", len(rows))
	}
	if rows[0]["username"] != "erin" || rows[0]["ip"] != "203.0.113.9" {
		t.Fatalf("detail = %v, want username and ip", rows[0])
	}
	if rows[0]["user_id"] != target.ID {
		t.Fatalf("detail user_id = %v, want %s", rows[0]["user_id"], target.ID)
	}
	// 审计不得落令牌明文。
	env.st.mu.Lock()
	defer env.st.mu.Unlock()
	for i := range env.st.auditLogs {
		if env.st.auditLogs[i].Action == "auth.invite_redeem_self_rejected" &&
			strings.Contains(string(env.st.auditLogs[i].Detail), d.token) {
			t.Fatal("audit detail leaked the raw token")
		}
	}
}
