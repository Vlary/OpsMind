// rbac_matrix_test.go 是 RBAC 的**穷举**越权矩阵测试（契约 12.2/12.3/12.4）：
//
//  1. 规则表自检：routeRules 与 gin 实际注册路由双向对账——登记了但没注册
//     （dead rule）、注册了但没登记（漏挂权限）、同一 method+path 重复登记
//     （表内自相矛盾）都直接红灯；
//  2. 矩阵穷举：4 个角色 × 每条非公开路由各发一次真实 HTTP 请求，只断言
//     「403 与否」（有权限→非 403；无权限→403），不依赖业务成功路径；
//  3. fail-closed：无会话（context 无 user）→ 401；未知角色 → 403；
//  4. 职责分离：approver 决定自己 requested_by 的审批 → 拒绝且原因可读。
//
// 全部走 newTestEnv（memStore + 真实中间件链），不启动 postgres。
package httpapi

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"aiops/internal/apierr"
	"aiops/internal/approvals"
	"aiops/internal/auth"
	"aiops/internal/authz"
	"aiops/internal/config"
	"aiops/internal/store"
	"aiops/internal/termx"
)

// rbacProbeID 是路径参数占位符：必须是合法 UUID，让 handler 走到「资源
// 不存在」的 404 而不是 400，从而把「403 与否」的断言与业务校验解耦。
const rbacProbeID = "11111111-1111-4111-8111-111111111111"

// rbacInlinePermissions 记录 guardInHandler 路由在 handler 内实际使用的
// 权限集合。routeRules 对 guardInHandler 只声明「权限意图」（Perm 是文档
// 字段，不是路由层实际守卫），因此矩阵期望必须以 handler 实现为准：
//   - conversation_handlers.go 的会话目录用 authz.AuthorizeAny(chat, audit)
//     （owner 自读或审计员跨用户只读，第 4 轮走查 medium 起与 /api/replays
//     同源）；会话详情/CRUD 仍只用单权限；
//   - 回放端点（replay_handlers.go:81）同样 AuthorizeAny(chat, audit)；
//   - 其余 handler 内联路由（会话 CRUD/chat/term/rdp WS）只用单权限。
//
// 表大小固定（3 项），不随输入增长。
var rbacInlinePermissions = map[string][]authz.Permission{
	"GET /api/conversations":            {authz.PermChat, authz.PermAudit},
	"GET /api/conversations/:id/replay": {authz.PermChat, authz.PermAudit},
	"GET /api/replays":                  {authz.PermChat, authz.PermAudit},
}

// rbacRuleKey 是 method+path 的唯一键（与 ruleIndex/appliedGuards 同构）。
func rbacRuleKey(method, path string) string { return method + " " + path }

// rbacRulePermissions 返回该规则实际要求的权限集合；guardAuthenticated /
// guardPublic 没有权限要求（返回 nil）。
func rbacRulePermissions(r routeRule) []authz.Permission {
	switch r.Kind {
	case guardPermission, guardInstancePermission, guardExternal:
		if r.Perm == "" {
			return nil
		}
		return []authz.Permission{r.Perm}
	case guardAnyPermission:
		return r.Perms
	case guardInHandler:
		if perms, ok := rbacInlinePermissions[rbacRuleKey(r.Method, r.Path)]; ok {
			return perms
		}
		if r.Perm == "" {
			return nil
		}
		return []authz.Permission{r.Perm}
	default:
		return nil
	}
}

// rbacEqualPermissions 比较两条规则实际要求的权限集合（顺序无关）。
// guardInHandler 不参与（路由层没有 guard 可对账）。
func rbacEqualPermissions(a, b routeRule) bool {
	as := make([]string, 0, 2)
	for _, p := range rbacRulePermissions(a) {
		as = append(as, string(p))
	}
	bs := make([]string, 0, 2)
	for _, p := range rbacRulePermissions(b) {
		bs = append(bs, string(p))
	}
	sort.Strings(as)
	sort.Strings(bs)
	return strings.Join(as, ",") == strings.Join(bs, ",")
}

// rbacRoleAllowed 报告角色是否被允许进入该路由的 handler。
// guardAuthenticated 对任何已认证用户放行（unknown role 也放行——权限
// 判定只在 guardPermission/guardAny 处失败关闭）。
func rbacRoleAllowed(role store.Role, r routeRule) bool {
	if r.Kind == guardAuthenticated {
		return true
	}
	for _, p := range rbacRulePermissions(r) {
		if authz.Has(role, p) {
			return true
		}
	}
	return false
}

// rbacDenyStatus 返回无权限时的期望状态码。
//
// 对 guardInstancePermission（如 GET /approvals/:id）契约要求「无权限且非
// owner 一律 404，不泄露资源是否存在」（12.3 第 3 条 / 12.4 第 2 条），
// 其余守卫一律 403 FORBIDDEN（12.4 第 1 条）。
func rbacDenyStatus(r routeRule) int {
	if r.Kind == guardInstancePermission {
		return http.StatusNotFound
	}
	return http.StatusForbidden
}

// rbacDescribeRule 生成可读的子测试名与失败信息片段。
func rbacDescribeRule(r routeRule) string {
	return r.Method + " " + r.Path
}

// rbacSortedRules 返回按 path+method 排序的规则副本（稳定输出）。
func rbacSortedRules() []routeRule {
	out := append([]routeRule(nil), routeRules...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Method < out[j].Method
	})
	return out
}

// ---------------------------------------------------------------------------
// 1. 规则表自检
// ---------------------------------------------------------------------------

// TestRBACMatrixRuleTableMatchesRouter 双向对账 routeRules 与真实路由：
//
//   - 每条规则必须对应一条已注册的真实路由（抓「登记了但路由没注册」）；
//   - 每条 /api 路由必须恰好有一条规则（抓「路由注册了但漏挂权限」与重复登记）；
//   - 需要路由层守卫的规则必须真的装上了守卫（appliedGuards）。
func TestRBACMatrixRuleTableMatchesRouter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(&Deps{
		Config: &config.Config{AllowedOrigins: []string{testOrigin}},
		Clock:  time.Now,
	})

	registered := make(map[string]int, len(routeRules))
	routeList := router.Routes()
	for _, ri := range routeList {
		if !strings.HasPrefix(ri.Path, "/api/") {
			continue // /healthz 与静态资源不在 RBAC 范围。
		}
		registered[rbacRuleKey(ri.Method, ri.Path)]++
	}

	ruleCounts := make(map[string]int, len(routeRules))
	for _, r := range routeRules {
		key := rbacRuleKey(r.Method, r.Path)
		ruleCounts[key]++

		// 守卫种类必须已知，且权限载荷与种类匹配（防止空权限的假守卫）。
		switch r.Kind {
		case guardPermission, guardInstancePermission, guardExternal:
			if r.Perm == "" {
				t.Errorf("rule %s kind=%s has empty permission", key, r.Kind)
			}
		case guardAnyPermission:
			if len(r.Perms) == 0 {
				t.Errorf("rule %s kind=%s has empty permission list", key, r.Kind)
			}
		case guardAuthenticated, guardInHandler, guardPublic:
			// 无需权限载荷。
		default:
			t.Errorf("rule %s has unknown guard kind %q", key, r.Kind)
		}

		if registered[key] == 0 {
			t.Errorf("rule %s is registered in routeRules but no such route exists in gin.Routes() (规则登记了但路由未注册)", key)
		}
	}

	// 每条路由必须恰好一条规则——0 条=漏挂权限；>1 条=表内自相矛盾
	// （ruleIndex 会静默覆盖，先注册的那条永远不会生效）。
	for key := range registered {
		switch ruleCounts[key] {
		case 0:
			t.Errorf("route %s has no permission rule (路由注册了但漏挂权限)", key)
		case 1:
			// OK
		default:
			t.Errorf("route %s has %d permission rules, want exactly 1", key, ruleCounts[key])
		}
	}

	// 权限载荷对账：规则声明与真正装配到路由上的 guard 必须是同一组权限
	// （防止「表里写 asset:read、实际挂 asset:write」这类错挂）。
	// guardExternal 允许由其他文件注册，故不强制存在；guardAuthenticated
	// 目前直接在 router.go 的 protected 组注册（无 recordApplied），
	// 其认证性由 TestRBACMatrixFailClosed 的全路由未登录扫描兜底。
	applied := appliedGuardRules()
	for _, r := range routeRules {
		key := rbacRuleKey(r.Method, r.Path)
		switch r.Kind {
		case guardPublic, guardInHandler:
			continue
		}
		appliedRule, ok := applied[key]
		if !ok {
			if r.Kind == guardPermission || r.Kind == guardAnyPermission {
				t.Errorf("rule %s (kind=%s) has no applied route guard (权限中间件未装配)", key, r.Kind)
			}
			continue
		}
		if !rbacEqualPermissions(r, appliedRule) {
			t.Errorf("rule %s declares permissions %v but the applied guard enforces %v",
				key, rbacRulePermissions(r), rbacRulePermissions(appliedRule))
		}
	}

	// 装配了守卫但路由不存在（反向泄漏）也失败。
	for key := range applied {
		if registered[key] == 0 {
			t.Errorf("applied guard %s exists but gin has no such route", key)
		}
	}
}

// ---------------------------------------------------------------------------
// 2. 全角色 × 全路由矩阵
// ---------------------------------------------------------------------------

// newRBACMatrixEnv 在 newTestEnv 基础上补齐终端的 Term 依赖并重建路由。
//
// 原因：/api/term/sessions/:id/ws 的 handler 在权限判定**之前**检查
// `d.Term == nil`（term_handlers.go:399）；newTestEnv 未注入 Term，会让
// 无权限角色拿到 500 而不是 403，矩阵就无法验证这条路由的权限守卫。
// 其余依赖（memStore/auth/audit/approvals/streams/...）全部复用
// newTestEnv，不启动 postgres。
func newRBACMatrixEnv(t *testing.T) *testEnv {
	t.Helper()
	env := newTestEnv(t)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	term := termx.NewManager(termx.Config{}, env.st, env.sshExec, env.auditW, time.Now, log)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		term.Shutdown(ctx)
	})

	env.router = NewRouter(&Deps{
		Config:    &config.Config{AllowedOrigins: []string{testOrigin}, PublicOrigin: testOrigin, WebDir: ""},
		Log:       log,
		Store:     env.st,
		Cipher:    env.cipher,
		Auth:      env.authSvc,
		Limiter:   auth.NewLoginLimiter(1000, time.Second, time.Now),
		Approvals: env.apprSvc,
		LLM:       env.llmReg,
		SSH:       env.sshExec,
		NetCLI:    env.netExec,
		DB:        env.dbExec,
		Audit:     env.auditW,
		Streams:   env.streams,
		Term:      term,
		Clock:     time.Now,
		Version:   "test",
	})
	return env
}

// rbacActor 是一个矩阵身份：角色 + 会话 + 所属终端会话（WS 归属校验需要）。
type rbacActor struct {
	name          string
	role          store.Role
	username      string
	userID        string
	cookie        string
	termSessionID string
}

// newRBACMatrixActors 建立契约 12.1 的四个角色身份。
//
// 每个角色额外创建一条属于自己的 active 终端会话：/term/sessions/:id/ws
// 在 handler 里先查会话（404）后判权限（403），没有真实会话行时无权限角色
// 会得到 404 而不是 403，无法验证权限守卫。
func newRBACMatrixActors(t *testing.T, env *testEnv) []rbacActor {
	t.Helper()
	ctx := context.Background()

	defs := []struct {
		name     string
		role     store.Role
		username string
	}{
		{"admin", store.RoleAdmin, "admin"},
		{"operator", store.RoleOperator, "rbac-op"},
		{"approver", store.RoleApprover, "rbac-approver"},
		{"auditor", store.RoleAuditor, "rbac-auditor"},
	}

	actors := make([]rbacActor, 0, len(defs))
	for _, d := range defs {
		var user store.User
		var cookie string
		if d.role == store.RoleAdmin {
			u, err := env.st.Users().ByUsername(ctx, d.username)
			if err != nil {
				t.Fatalf("load admin user: %v", err)
			}
			user, cookie = u, env.cookie
		} else {
			user = addTestUser(t, env, d.username, testPassword, d.role, true)
			cookie = loginAs(t, env, d.username, testPassword)
		}

		sess, err := env.st.TerminalSessions().Create(ctx, store.CreateTerminalSessionParams{
			ServerID:  rbacProbeID,
			UserID:    user.ID,
			Cols:      120,
			Rows:      40,
			StartedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatalf("create term session for %s: %v", d.name, err)
		}

		actors = append(actors, rbacActor{
			name:          d.name,
			role:          d.role,
			username:      d.username,
			userID:        user.ID,
			cookie:        cookie,
			termSessionID: sess.ID,
		})
	}
	return actors
}

// rbacProbePath 把路由 pattern 物化为可请求的具体路径。
func rbacProbePath(r routeRule, actor rbacActor) string {
	if r.Path == "/api/term/sessions/:id/ws" {
		id := actor.termSessionID
		if id == "" {
			id = rbacProbeID
		}
		return "/api/term/sessions/" + id + "/ws"
	}
	return strings.NewReplacer(":cid", rbacProbeID, ":id", rbacProbeID).Replace(r.Path)
}

// TestRBACMatrixAllRolesAllRoutes 是核心穷举矩阵：
//
//	admin/operator/approver/auditor × 每条非公开路由 → 一次真实请求
//
// 有权限：断言不是 401/403（可能是 200/400/404/422/500 等业务结果，
// 不断言具体业务成功，避免业务逻辑变化导致矩阵脆弱）；
// 无权限：断言精确的拒绝状态（403，实例规则 404）且错误体可读。
func TestRBACMatrixAllRolesAllRoutes(t *testing.T) {
	env := newRBACMatrixEnv(t)
	actors := newRBACMatrixActors(t, env)
	rules := rbacSortedRules()

	// 统计实际执行的断言数，便于在输出中确认矩阵规模。
	assertions := 0
	for _, r := range rules {
		if r.Kind == guardPublic {
			// 公开端点（登录/邀请接受）不参与角色矩阵：它们没有已认证身份，
			// 由 Origin+限流+一次性 token 保护（契约 12.1/12.3），
			// 在 fail-closed 之外单独说明。
			continue
		}

		for _, actor := range actors {
			actor := actor
			r := r
			name := fmt.Sprintf("%s/%s", actor.name, rbacDescribeRule(r))
			t.Run(name, func(t *testing.T) {
				path := rbacProbePath(r, actor)
				cookie := actor.cookie

				// logout 会吊销当前会话：用一次性新会话发这一条，避免
				// 影响同一角色后续路由。
				if r.Method == http.MethodPost && r.Path == "/api/auth/logout" {
					cookie = loginAs(t, env, actor.username, testPassword)
				}

				rec := env.doAs(cookie, r.Method, path, "")
				assertions++

				if rbacRoleAllowed(actor.role, r) {
					if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
						t.Fatalf("role=%s method=%s path=%s expected=allowed (non-401/403) actual=%d body=%s",
							actor.name, r.Method, path, rec.Code, rec.Body.String())
					}
					return
				}

				want := rbacDenyStatus(r)
				if rec.Code != want {
					t.Fatalf("role=%s method=%s path=%s expected=%d (%s) actual=%d body=%s",
						actor.name, r.Method, path, want, rbacDenyStatusText(r), rec.Code, rec.Body.String())
				}
				code, msg := errorBody(t, rec)
				if want == http.StatusForbidden {
					if code != authz.CodeForbidden {
						t.Fatalf("role=%s method=%s path=%s expected=403 %s actual code=%q body=%s",
							actor.name, r.Method, path, authz.CodeForbidden, code, rec.Body.String())
					}
				} else if want == http.StatusNotFound && code == "" {
					t.Fatalf("role=%s method=%s path=%s expected=404 with error body actual body=%s",
						actor.name, r.Method, path, rec.Body.String())
				}
				if strings.TrimSpace(msg) == "" {
					t.Fatalf("role=%s method=%s path=%s expected=readable denial message actual body=%s",
						actor.name, r.Method, path, rec.Body.String())
				}
			})
		}
	}

	// 矩阵规模自检：4 角色 × 非公开路由数。防止 routeRules 被意外清空时
	// 测试「零断言通过」。用 -run 只跑单个子测试时（模式里带 "/"）跳过，
	// 否则调试单条路由必然被这条规模断言误伤。
	protected := 0
	for _, r := range rules {
		if r.Kind != guardPublic {
			protected++
		}
	}
	subtestFiltered := false
	if f := flag.Lookup("test.run"); f != nil {
		subtestFiltered = strings.Contains(f.Value.String(), "/")
	}
	if want := protected * len(actors); !subtestFiltered && assertions != want {
		t.Fatalf("matrix assertions = %d, want %d (%d routes × %d roles)", assertions, want, protected, len(actors))
	}
	t.Logf("RBAC matrix: %d protected routes × %d roles = %d cases", protected, len(actors), protected*len(actors))
}

func rbacDenyStatusText(r routeRule) string {
	if r.Kind == guardInstancePermission {
		return "instance rule: 无权限一律 404，不泄露存在性"
	}
	return "permission denied"
}

// ---------------------------------------------------------------------------
// 3. fail-closed
// ---------------------------------------------------------------------------

// TestRBACMatrixFailClosed 断言两处失败关闭：
//   - 没有已认证用户（context 无 user / 无会话）→ 401，绝不进入 handler；
//   - 未知角色（不在四类映射内）→ 403，绝不被当成有权限。
func TestRBACMatrixFailClosed(t *testing.T) {
	env := newTestEnv(t)

	t.Run("no session cookie returns 401", func(t *testing.T) {
		rec := env.doAs("", http.MethodGet, "/api/servers", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("role=<none> method=GET path=/api/servers expected=401 actual=%d body=%s",
				rec.Code, rec.Body.String())
		}
		if code, _ := errorBody(t, rec); code != apierr.AuthRequired {
			t.Fatalf("401 code = %q, want %q", code, apierr.AuthRequired)
		}
	})

	t.Run("guard without user in context returns 401", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/servers", nil)
		// 直接执行权限守卫：context 里没有 requireAuth 注入的 user。
		authz.RequirePermission(authz.PermAssetsRead)(c)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("role=<anonymous> method=GET path=/api/servers expected=401 actual=%d body=%s",
				rec.Code, rec.Body.String())
		}
	})

	t.Run("unknown role denied with 403", func(t *testing.T) {
		ghostRole := store.Role("rbac-ghost-role")
		if store.Role(ghostRole).Valid() {
			t.Fatalf("ghost role must be invalid")
		}
		// 未知角色在权限映射里必须零权限（失败关闭）。
		for _, p := range authz.AllPermissions {
			if authz.Has(ghostRole, p) {
				t.Fatalf("unknown role %q unexpectedly has permission %q", ghostRole, p)
			}
		}

		addTestUser(t, env, "rbac-ghost", testPassword, ghostRole, true)
		cookie := loginAs(t, env, "rbac-ghost", testPassword)
		rec := env.doAs(cookie, http.MethodGet, "/api/servers", "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("role=%s method=GET path=/api/servers expected=403 actual=%d body=%s",
				ghostRole, rec.Code, rec.Body.String())
		}
		if code, msg := errorBody(t, rec); code != authz.CodeForbidden || strings.TrimSpace(msg) == "" {
			t.Fatalf("role=%s expected 403 %s with message actual code=%q msg=%q",
				ghostRole, authz.CodeForbidden, code, msg)
		}
	})
}

// TestRBACMatrixUnauthenticatedSweep 对每条非公开路由发一次「无会话」请求，
// 断言全部 401 AUTH_REQUIRED。补足单点用例：即使某条路由被注册到
// requireAuth 组之外（或 handler 忘了自己鉴权），这里也会变红——这正是
// 「context 里没有 user 必须 401」在路由规模上的穷举版本。
func TestRBACMatrixUnauthenticatedSweep(t *testing.T) {
	env := newRBACMatrixEnv(t)
	checked := 0
	for _, r := range rbacSortedRules() {
		if r.Kind == guardPublic {
			continue // 登录/邀请接受：公开端点，设计上不要求登录。
		}
		path := rbacProbePath(r, rbacActor{})
		rec := env.doAs("", r.Method, path, "")
		checked++
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("role=<anonymous> method=%s path=%s expected=401 actual=%d body=%s",
				r.Method, path, rec.Code, rec.Body.String())
			continue
		}
		if code, _ := errorBody(t, rec); code != apierr.AuthRequired {
			t.Errorf("role=<anonymous> method=%s path=%s expected code %s actual=%q",
				r.Method, path, apierr.AuthRequired, code)
		}
	}
	if checked == 0 {
		t.Fatal("unauthenticated sweep checked 0 routes")
	}
	t.Logf("unauthenticated sweep: %d routes", checked)
}

// ---------------------------------------------------------------------------
// 4. 职责分离（SoD）
// ---------------------------------------------------------------------------

// TestRBACMatrixSeparationOfDuties 断言 approver 不能决定自己 requested_by
// 的审批（契约 12.3 第 6 条 / 12.4 第 4 条）：
//   - deny 走到 Service.Decide 的自审检查 → 403 APPROVAL_SELF_DECISION；
//   - approve 也必须返回 APPROVAL_SELF_DECISION：SoD 先于 handler 的发起人
//     执行权限复检判定。此前 approver 无 exec:write，复检先行把自审短路成
//     FORBIDDEN（第 6 轮走查 low——直连 API 的客户端无法区分自审与普通
//     无权限）；
//   - 两次拒绝后审批必须保持 pending（绝不落 decided_by）。
func TestRBACMatrixSeparationOfDuties(t *testing.T) {
	env := newTestEnv(t)
	requester := addTestUser(t, env, "rbac-sod-requester", testPassword, store.RoleApprover, true)
	cookie := loginAs(t, env, "rbac-sod-requester", testPassword)

	ctx := context.Background()
	ap, err := env.apprSvc.Create(ctx, approvals.CreateRequest{
		ConversationID: testConvPtr("conv-rbac-sod"),
		ToolCallID:     testConvPtr("tc-rbac-sod"),
		Command:        "systemctl restart nginx",
		RiskLevel:      "needs_approval",
		RuleID:         "SERVICE_CHANGE",
		Reason:         "rbac matrix SoD",
		RequestedBy:    requester.ID,
	})
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}

	t.Run("approver deny own approval returns 403 APPROVAL_SELF_DECISION", func(t *testing.T) {
		rec := env.doAs(cookie, http.MethodPost, "/api/approvals/"+ap.ID+"/decide", `{"decision":"deny"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("role=approver method=POST path=/api/approvals/%s/decide expected=403 actual=%d body=%s",
				ap.ID, rec.Code, rec.Body.String())
		}
		code, msg := errorBody(t, rec)
		if code != "APPROVAL_SELF_DECISION" {
			t.Fatalf("role=approver expected code APPROVAL_SELF_DECISION actual=%q body=%s", code, rec.Body.String())
		}
		if !strings.Contains(msg, "requester cannot decide own approval") {
			t.Fatalf("role=approver expected readable SoD reason actual msg=%q", msg)
		}
	})

	t.Run("approver approve own approval is rejected before execution", func(t *testing.T) {
		rec := env.doAs(cookie, http.MethodPost, "/api/approvals/"+ap.ID+"/decide", `{"decision":"approve"}`)
		if rec.Code == http.StatusOK {
			t.Fatalf("role=approver method=POST path=/api/approvals/%s/decide expected=denied (not 200) actual=200 body=%s",
				ap.ID, rec.Body.String())
		}
		if rec.Code != http.StatusForbidden {
			t.Fatalf("role=approver method=POST path=/api/approvals/%s/decide expected=403 actual=%d body=%s",
				ap.ID, rec.Code, rec.Body.String())
		}
		code, msg := errorBody(t, rec)
		if strings.TrimSpace(code) == "" || strings.TrimSpace(msg) == "" {
			t.Fatalf("role=approver expected readable denial, actual code=%q msg=%q", code, msg)
		}
		// SoD 必须先于发起人执行权限复检：approver 无 exec:write，若复检
		// 先行会返回 FORBIDDEN，直连 API 的客户端无法区分自审与普通无权限。
		t.Logf("approve-self denial code=%s message=%q", code, msg)
		if code != "APPROVAL_SELF_DECISION" {
			t.Fatalf("role=approver expected APPROVAL_SELF_DECISION actual=%q body=%s", code, rec.Body.String())
		}
	})

	// 第 6 轮走查 low 的原始场景：source=console 的审批由 approver 发起，
	// 该角色已无 exec:write；直连 API 批准必须得到 APPROVAL_SELF_DECISION
	//（而不是发起人权限复检的 FORBIDDEN），且审批保持 pending。
	t.Run("console approval requested by exec-denied approver returns APPROVAL_SELF_DECISION", func(t *testing.T) {
		consoleAp, err := env.apprSvc.Create(ctx, approvals.CreateRequest{
			Source:      "console",
			Command:     "docker restart r6",
			RiskLevel:   "needs_approval",
			RuleID:      "CONTAINER_CHANGE",
			Reason:      "round 6 self decision",
			RequestedBy: requester.ID,
		})
		if err != nil {
			t.Fatalf("create console approval: %v", err)
		}
		rec := env.doAs(cookie, http.MethodPost, "/api/approvals/"+consoleAp.ID+"/decide", `{"decision":"approve"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("console self approve = %d %s", rec.Code, rec.Body.String())
		}
		code, _ := errorBody(t, rec)
		if code != "APPROVAL_SELF_DECISION" {
			t.Fatalf("console self approve code = %q, want APPROVAL_SELF_DECISION body=%s", code, rec.Body.String())
		}
		fresh, err := env.apprSvc.Get(ctx, consoleAp.ID)
		if err != nil {
			t.Fatalf("reload console approval: %v", err)
		}
		if fresh.Status != store.ApprovalPending || fresh.DecidedBy != nil {
			t.Fatalf("console approval = %+v, want pending without decided_by", fresh)
		}
	})

	fresh, err := env.apprSvc.Get(ctx, ap.ID)
	if err != nil {
		t.Fatalf("reload approval: %v", err)
	}
	if fresh.Status != store.ApprovalPending {
		t.Fatalf("approval status after self-decision attempts = %q, want pending", fresh.Status)
	}
	if fresh.DecidedBy != nil {
		t.Fatalf("approval decided_by after self-decision attempts = %q, want nil", *fresh.DecidedBy)
	}
}

// ---------------------------------------------------------------------------
// 5. 独立手写期望清单（不读 routeRules 的第二道防线）
// ---------------------------------------------------------------------------

// rbacHandwrittenExpectation 是一条独立手写的角色能力边界断言。allowed
// 表示该角色「应当能走到 handler」（状态码非 401/403，可能是 200/400/404
// 等业务结果）；!allowed 表示「必须被权限层拒绝」（精确 403 + FORBIDDEN）。
type rbacHandwrittenExpectation struct {
	role    store.Role
	method  string
	path    string
	body    string
	allowed bool
	reason  string
}

// rbacHandwrittenExpectations 是独立手写的核心能力边界清单（契约
// 12.2/12.3/12.4 的第二道防线）。穷举矩阵（TestRBACMatrixAllRolesAllRoutes）
// 的期望由 rbacRoleAllowed 从 routeRules 推导——期望值取自路由表自身，
// 等于自己考自己；本清单从契约 12.2 的角色职责出发手写，不读 routeRules、
// 不做权限推导，覆盖四类角色最核心的「必须允许」与「必须拒绝」端点。
// 两侧不一致时必有一处是真 bug（路由表挂错或本清单过时）。
//
// 能力边界（注意本清单检不出什么）：诊断 fix 挂 exec:write 的**权限归属**
// 不由本清单锁定——四个固定角色里没有「有 exec:read、无 exec:write」的
// 身份（operator 两者都有，approver/auditor 两者都无），fix 误挂回
// exec:read 时 operator 仍放行、approver/auditor 仍拒绝，本测试照样全绿。
// 权限归属由 TestRBACMatrixPermissionBindings 对实际装配守卫逐端点断言
// （对账测试 TestRBACMatrixRuleTableMatchesRouter 也会变红，但它断言的是
// routeRules 与装配一致，表和装配一起改错时只有归属清单能抓）。
var rbacHandwrittenExpectations = []rbacHandwrittenExpectation{
	// ---- operator：可对话/巡检/执行（含诊断 fix），但不能批准审批、
	// 不能放宽门限、不能写资产、不能管用户 ----
	{store.RoleOperator, http.MethodPost, "/api/conversations", "", true, "operator 可发起对话（chat:use）"},
	{store.RoleOperator, http.MethodGet, "/api/servers", "", true, "operator 可读资产清单（asset:read）"},
	{store.RoleOperator, http.MethodGet, "/api/monitor/overview", "", true, "operator 可读监控（monitor:read）"},
	{store.RoleOperator, http.MethodPost, "/api/ops/preview-risk", "", true, "operator 可做风险预览（exec:read）"},
	{store.RoleOperator, http.MethodGet, "/api/batch/jobs", "", true, "operator 可读批量任务（exec:read）"},
	{store.RoleOperator, http.MethodPost, "/api/diagnosis/sessions/" + rbacProbeID + "/fix", `{"command":"systemctl restart nginx"}`, true, "operator 可发起诊断修复（审批减负批起挂 exec:write）"},
	{store.RoleOperator, http.MethodPost, "/api/approvals/" + rbacProbeID + "/decide", `{"decision":"deny"}`, false, "operator 不能批准审批（无 approval:decide）"},
	{store.RoleOperator, http.MethodPut, "/api/settings", `{"approval_mode":"none"}`, false, "operator 不能放宽审批门限（无 approval:policy）"},
	{store.RoleOperator, http.MethodPost, "/api/servers", `{}`, false, "operator 不能创建资产（无 asset:write）"},
	{store.RoleOperator, http.MethodGet, "/api/users", "", false, "operator 不能读用户管理（无 user:read）"},

	// ---- approver：可读审批/批准，但不能发对话、不能执行写命令、
	// 不能放宽门限、不能读审计 ----
	{store.RoleApprover, http.MethodGet, "/api/approvals", "", true, "approver 可读审批列表（approval:read）"},
	{store.RoleApprover, http.MethodGet, "/api/approvals/" + rbacProbeID + "/context", "", true, "approver 可读审批上下文（approval:read）"},
	{store.RoleApprover, http.MethodPost, "/api/approvals/" + rbacProbeID + "/decide", `{"decision":"deny"}`, true, "approver 可决定审批（approval:decide；审批不存在是 404 业务结果）"},
	{store.RoleApprover, http.MethodGet, "/api/servers", "", true, "approver 可读资产清单（asset:read）"},
	{store.RoleApprover, http.MethodGet, "/api/databases", "", true, "approver 可读数据库清单（asset:read）"},
	{store.RoleApprover, http.MethodPost, "/api/conversations", "", false, "approver 不能发对话（无 chat:use）"},
	{store.RoleApprover, http.MethodPost, "/api/batch/jobs", `{}`, false, "approver 不能创建批量执行（无 exec:write）"},
	{store.RoleApprover, http.MethodPost, "/api/diagnosis/sessions/" + rbacProbeID + "/fix", `{"command":"systemctl restart nginx"}`, false, "approver 不能发起诊断修复（审批减负批起挂 exec:write，approver 无此权限）"},
	{store.RoleApprover, http.MethodPut, "/api/settings", `{"approval_mode":"none"}`, false, "approver 不能放宽审批门限（无 approval:policy）"},
	{store.RoleApprover, http.MethodGet, "/api/audit", "", false, "approver 不能读审计（无 audit:read）"},

	// ---- auditor：只能读审计与回放目录，不能发对话/执行/读审批 ----
	{store.RoleAuditor, http.MethodGet, "/api/audit", "", true, "auditor 可读审计（audit:read）"},
	{store.RoleAuditor, http.MethodGet, "/api/audit/verify", "", true, "auditor 可校验审计链（audit:read）"},
	{store.RoleAuditor, http.MethodGet, "/api/term/sessions", "", true, "auditor 可读终端会话目录（terminal|audit 任一）"},
	{store.RoleAuditor, http.MethodGet, "/api/term/recordings", "", true, "auditor 可读终端录像目录（terminal|audit 任一）"},
	{store.RoleAuditor, http.MethodGet, "/api/rdp/sessions", "", true, "auditor 可读 RDP 会话目录（terminal|audit 任一）"},
	{store.RoleAuditor, http.MethodGet, "/api/conversations", "", true, "auditor 可跨用户只读会话目录（audit:read）"},
	{store.RoleAuditor, http.MethodPost, "/api/conversations", "", false, "auditor 不能发对话（无 chat:use）"},
	{store.RoleAuditor, http.MethodGet, "/api/approvals", "", false, "auditor 不能读审批列表（无 approval:read）"},
	{store.RoleAuditor, http.MethodGet, "/api/servers", "", false, "auditor 不能读资产清单（无 asset:read）"},
	{store.RoleAuditor, http.MethodPost, "/api/approvals/" + rbacProbeID + "/decide", `{"decision":"deny"}`, false, "auditor 不能决定审批（无 approval:decide）"},

	// ---- admin：全部允许（抽查各权限域的关键端点；无拒绝项） ----
	{store.RoleAdmin, http.MethodPost, "/api/conversations", "", true, "admin 可发对话"},
	{store.RoleAdmin, http.MethodPost, "/api/servers", `{}`, true, "admin 可创建资产（asset:write）"},
	{store.RoleAdmin, http.MethodPost, "/api/approvals/" + rbacProbeID + "/decide", `{"decision":"deny"}`, true, "admin 可决定审批（approval:decide）"},
	{store.RoleAdmin, http.MethodPut, "/api/settings", `{"approval_mode":"standard"}`, true, "admin 可改全局设置（approval:policy；standard 非放宽，直接落库）"},
	{store.RoleAdmin, http.MethodPost, "/api/users", `{}`, true, "admin 可创建用户（user:write）"},
	{store.RoleAdmin, http.MethodGet, "/api/audit", "", true, "admin 可读审计（audit:read）"},
	{store.RoleAdmin, http.MethodPost, "/api/diagnosis/sessions/" + rbacProbeID + "/fix", `{"command":"systemctl restart nginx"}`, true, "admin 可发起诊断修复（审批减负批起挂 exec:write）"},
	{store.RoleAdmin, http.MethodPost, "/api/batch/jobs", `{}`, true, "admin 可创建批量执行（exec:write）"},
}

// TestRBACMatrixHandwrittenExpectations 用真实 HTTP 请求逐条断言上面手写
// 清单：allowed → 非 401/403；!allowed → 精确 403 FORBIDDEN 且理由可读。
// 与穷举矩阵不同，这里的期望完全独立于 routeRules——routeRules 与角色
// 权限集不一致时（例如角色被误赋权限）本测试独立变红。注意它检不出
// 「读写权限挂错路由」：四个固定角色里没有「有 exec:read、无 exec:write」
// 的身份，端点挂错同域权限时逐角色结果不变——那类错误由下面的
// TestRBACMatrixPermissionBindings 抓。
func TestRBACMatrixHandwrittenExpectations(t *testing.T) {
	env := newRBACMatrixEnv(t)
	actors := newRBACMatrixActors(t, env)
	byRole := make(map[store.Role]rbacActor, len(actors))
	for _, a := range actors {
		byRole[a.role] = a
	}

	for i, e := range rbacHandwrittenExpectations {
		actor, ok := byRole[e.role]
		if !ok {
			t.Fatalf("expectation #%d references role without actor: %s", i, e.role)
		}
		e := e
		t.Run(fmt.Sprintf("%s/%s %s", actor.name, e.method, e.path), func(t *testing.T) {
			rec := env.doAs(actor.cookie, e.method, e.path, e.body)
			if e.allowed {
				if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
					t.Fatalf("role=%s method=%s path=%s expected=allowed (%s) actual=%d body=%s",
						actor.name, e.method, e.path, e.reason, rec.Code, rec.Body.String())
				}
				return
			}
			if rec.Code != http.StatusForbidden {
				t.Fatalf("role=%s method=%s path=%s expected=403 (%s) actual=%d body=%s",
					actor.name, e.method, e.path, e.reason, rec.Code, rec.Body.String())
			}
			code, msg := errorBody(t, rec)
			if code != authz.CodeForbidden || strings.TrimSpace(msg) == "" {
				t.Fatalf("role=%s method=%s path=%s expected readable FORBIDDEN actual code=%q msg=%q",
					actor.name, e.method, e.path, code, msg)
			}
		})
	}
}

// rbacPermissionBinding 是一条「关键端点 → 期望装配的权限」手写断言。
// perm 是期望**实际挂在路由上的守卫权限**（appliedGuardRules 的装配结果，
// 不是 routeRules 的声明）——期望值手写、不推导，routeRules 表写错或
// d.guard 装配错，任意一处与本清单不符即红灯。
type rbacPermissionBinding struct {
	method string
	path   string
	perm   authz.Permission
	reason string
}

// rbacPermissionBindings 手写钉死易混淆的读/写权限对与敏感端点的权限
// 归属（契约 12.3 第 1 条的第三道防线）：approval:read 对 approval:decide、
// monitor:read 对 monitor:manage、asset:read 对 asset:write、exec:read 对
// exec:write，以及诊断修复、用户管理、门限放宽、终端/RDP 授权撤销。
// TestRBACMatrixHandwrittenExpectations 的逐角色 HTTP 断言检不出这类错挂
// （四个固定角色里没有「有 exec:read、无 exec:write」的身份），对账测试
// 只断言「routeRules 与装配一致」——表和装配一起改错时只有本清单能抓。
var rbacPermissionBindings = []rbacPermissionBinding{
	// ---- 读/写成对域 ----
	{http.MethodGet, "/api/servers", authz.PermAssetsRead, "资产读（asset:read）"},
	{http.MethodPost, "/api/servers", authz.PermAssetsWrite, "资产写（asset:write，读端点不得挂写权限）"},
	{http.MethodGet, "/api/databases", authz.PermAssetsRead, "数据库读（asset:read）"},
	{http.MethodPost, "/api/databases", authz.PermAssetsWrite, "数据库写（asset:write）"},
	{http.MethodGet, "/api/approvals", authz.PermApprovalRead, "审批读（approval:read）"},
	{http.MethodPost, "/api/approvals/:id/decide", authz.PermApprovalDecide, "审批决定（approval:decide ≠ approval:read）"},
	{http.MethodGet, "/api/monitor/overview", authz.PermMetricsRead, "监控读（monitor:read）"},
	{http.MethodPut, "/api/monitor/collector", authz.PermAlertConfig, "采集配置（monitor:manage ≠ monitor:read）"},
	{http.MethodPost, "/api/alert-rules", authz.PermAlertConfig, "告警规则写（monitor:manage）"},
	{http.MethodGet, "/api/batch/jobs", authz.PermExecuteReadonly, "批量读（exec:read）"},
	{http.MethodPost, "/api/batch/jobs", authz.PermExecuteWrite, "批量执行（exec:write ≠ exec:read）"},
	{http.MethodPost, "/api/batch/jobs/:id/cancel", authz.PermExecuteWrite, "批量取消（exec:write）"},
	{http.MethodGet, "/api/servers/:id/containers", authz.PermExecuteReadonly, "容器读（exec:read）"},
	{http.MethodPost, "/api/servers/:id/containers/:cid/action", authz.PermExecuteWrite, "容器操作（exec:write——start 也改变容器状态）"},

	// ---- 敏感端点逐个钉死 ----
	{http.MethodPost, "/api/diagnosis/sessions/:id/fix", authz.PermExecuteWrite, "诊断修复实际执行写命令（审批减负批起从 exec:read 改挂 exec:write）"},
	{http.MethodPut, "/api/settings", authz.PermPolicyRequest, "审批门限放宽（approval:policy）"},
	{http.MethodGet, "/api/users", authz.PermUsersRead, "用户读（user:read）"},
	{http.MethodPost, "/api/users", authz.PermUsersWrite, "用户创建（user:write）"},
	{http.MethodDelete, "/api/term/grants/:id", authz.PermUsersWrite, "终端授权撤销（00017 起管理员治理动作，挂 user:write 而非 terminal:use）"},
	{http.MethodDelete, "/api/rdp/grants/:id", authz.PermUsersWrite, "RDP 授权撤销（同终端路径，user:write）"},
	{http.MethodGet, "/api/audit", authz.PermAudit, "审计读（audit:read）"},
}

// TestRBACMatrixPermissionBindings 对每个手写端点取 appliedGuardRules 里
// **实际装配**的守卫权限，与本清单的期望逐条比对（期望不从 routeRules
// 推导）。装配缺失（路由存在但没挂权限）同样红灯。
func TestRBACMatrixPermissionBindings(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(&Deps{
		Config: &config.Config{AllowedOrigins: []string{testOrigin}},
		Clock:  time.Now,
	})
	// 路由必须真实存在：清单里的 method+path 若没注册，对账无意义。
	registered := make(map[string]bool)
	for _, ri := range router.Routes() {
		if strings.HasPrefix(ri.Path, "/api/") {
			registered[rbacRuleKey(ri.Method, ri.Path)] = true
		}
	}
	applied := appliedGuardRules()
	for _, b := range rbacPermissionBindings {
		key := rbacRuleKey(b.method, b.path)
		if !registered[key] {
			t.Errorf("binding %s references an unregistered route (清单里的路由未注册，请改清单或注册路由)", key)
			continue
		}
		rule, ok := applied[key]
		if !ok {
			t.Errorf("route %s has no applied guard (路由存在但权限中间件未装配)", key)
			continue
		}
		got := rbacRulePermissions(rule)
		if len(got) != 1 || got[0] != b.perm {
			t.Errorf("route %s has applied permissions %v, want exactly [%s] (%s)",
				key, got, b.perm, b.reason)
		}
	}
}

// TestMeExposesDegradedState GET /api/auth/me 必须携带只读降级态
// single_admin_degraded，语义与 GET /api/settings 的同名字段一致（复用
// singleAdminDegraded 判定）。降级时命令审批没有人能批准——标记直接
// 放在当前用户上下文里，前端不必另读设置接口即可向发起人解释审批停滞
// 原因（GET /api/settings 虽然登录即可读，me 携带省一次往返）。
func TestMeExposesDegradedState(t *testing.T) {
	env := newTestEnv(t)
	type meResp struct {
		SingleAdminDegraded *bool `json:"single_admin_degraded"`
	}
	decode := func(cookie string) meResp {
		t.Helper()
		rec := env.doAs(cookie, http.MethodGet, "/api/auth/me", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET me = %d body = %s", rec.Code, rec.Body.String())
		}
		var out meResp
		decodeBody(t, rec, &out)
		return out
	}

	// 默认测试环境：admin + admin-second 两个启用管理员 → 非降级。
	normal := decode(env.cookie)
	if normal.SingleAdminDegraded == nil || *normal.SingleAdminDegraded {
		t.Fatalf("single_admin_degraded = %v, want false", normal.SingleAdminDegraded)
	}

	// 停用第二管理员 → 只剩 1 个可审批账号 → 降级；operator（无读设置
	// 权限）的 me 响应同样必须携带该标记。
	disableUserForTest(t, env, testSecondAdminUsername)
	addTestUser(t, env, "me-degraded-op", testPassword, store.RoleOperator, true)
	opCookie := loginAs(t, env, "me-degraded-op", testPassword)
	degraded := decode(opCookie)
	if degraded.SingleAdminDegraded == nil || !*degraded.SingleAdminDegraded {
		t.Fatalf("operator single_admin_degraded = %v, want true", degraded.SingleAdminDegraded)
	}
}
