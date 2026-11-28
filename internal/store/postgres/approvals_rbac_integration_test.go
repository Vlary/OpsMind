package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"aiops/internal/approvals"
	"aiops/internal/store"
)

// TestApprovalDecideSoDAndGrantLookup 契约 12.3 第 6/12 条：
//   - Decide 的 UPDATE 自带 requested_by <> decided_by（DB 第二道防线）；
//   - terminal grant 批准后永久可用（00017）：查找幂等、不写 consumed_at，
//     归属（用户/服务器/类型）不匹配一律失败关闭。
func TestApprovalDecideSoDAndGrantLookup(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	approver, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-approver", PasswordHash: "$2a$12$rbacapprover",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-sod", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "console", ServerID: &server.ID, ServerName: server.Name,
		Command: "uptime", RiskLevel: "safe",
		ExpiresAt: now.Add(time.Hour), CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 发起人自审 → 0 行（UPDATE 条件命中 requested_by <> decided_by），
	// store 返回 ErrConflict 且审批保持 pending。
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: ap.ID, Status: store.ApprovalApproved, DecidedBy: owner, DecidedAt: now,
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("self decide = %v, want ErrConflict", err)
	}
	if got, _ := testDB.Approvals().Get(ctx, ap.ID); got.Status != store.ApprovalPending {
		t.Fatalf("status after self decide = %s, want pending", got.Status)
	}
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: ap.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: now,
	}); err != nil {
		t.Fatalf("approver decide: %v", err)
	}

	grants := store.GrantStoreOf(testDB)
	if grants == nil {
		t.Fatal("postgres approval store does not implement GrantStore")
	}
	kind := "term"
	// 00017：GrantExpiresAt 不再设置（新批准的授权永久可用，NULL 落库）；
	// pending 行仍要 30 分钟内被批准（expires_at 审批窗口不变）。
	grant, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "terminal", ServerID: &server.ID, ServerName: server.Name,
		Command: "", RiskLevel: "safe", GrantKind: &kind,
		ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: grant.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := testDB.Approvals().Get(ctx, grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.GrantExpiresAt != nil {
		t.Fatalf("approved grant_expires_at = %v, want NULL（00017 永久授权）", stored.GrantExpiresAt)
	}
	// 查找幂等：多次「消费」同一授权都成功且不写 consumed_at（批准一次
	// 永久可用，失效只有撤销与账号收敛）。
	for i := 1; i <= 2; i++ {
		found, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
			ApprovalID: grant.ID, UserID: owner, ServerID: server.ID, GrantKind: "term",
			Now: now.Add(time.Duration(i) * time.Minute),
		})
		if err != nil || found.ID != grant.ID || found.ConsumedAt != nil {
			t.Fatalf("lookup #%d = %+v, %v (want no consumed_at)", i, found, err)
		}
	}
	// 空 id 查找同语义（前端不再要求回传 grant_id）。
	if _, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
		UserID: owner, ServerID: server.ID, GrantKind: "term", Now: now.Add(3 * time.Minute),
	}); err != nil {
		t.Fatalf("lookup without id = %v, want the persistent grant", err)
	}
	// 他人授权不可用（requested_by 不匹配，fail-closed）。
	if _, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
		ApprovalID: grant.ID, UserID: approver.ID, ServerID: server.ID, GrantKind: "term", Now: now,
	}); !errors.Is(err, store.ErrGrantUnavailable) {
		t.Fatalf("foreign user = %v, want ErrGrantUnavailable", err)
	}
	// 跨服务器不可用（授权绑定服务器）。
	otherServer, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-sod-other", Host: "h2", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
		ApprovalID: grant.ID, UserID: owner, ServerID: otherServer.ID, GrantKind: "term", Now: now,
	}); !errors.Is(err, store.ErrGrantUnavailable) {
		t.Fatalf("cross-server lookup = %v, want ErrGrantUnavailable", err)
	}

	// 类型不匹配：rdp grant 用于 term。
	rdpKind := "rdp"
	rdpGrant, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "terminal", ServerID: &server.ID, ServerName: server.Name,
		Command: "", RiskLevel: "safe", GrantKind: &rdpKind,
		ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: rdpGrant.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
		ApprovalID: rdpGrant.ID, UserID: owner, ServerID: server.ID, GrantKind: "term", Now: now.Add(time.Minute),
	}); !errors.Is(err, store.ErrGrantKindMismatch) {
		t.Fatalf("kind mismatch = %v, want ErrGrantKindMismatch", err)
	}

	// 00017 撤销路径：管理员撤销后查找失败；重复撤销 ErrGrantUnavailable。
	admins := store.GrantAdminStoreOf(testDB)
	if admins == nil {
		t.Fatal("postgres approval store does not implement GrantAdminStore")
	}
	// GrantKind 必须与端点匹配（00017：跨类型撤销按「不存在」处理），撤销
	// 调用要带上与授权一致的类型。
	if _, err := admins.RevokeGrant(ctx, store.RevokeGrantParams{
		ApprovalID: grant.ID, GrantKind: "term", RevokedBy: approver.ID, Now: now.Add(4 * time.Minute),
	}); err != nil {
		t.Fatalf("revoke grant: %v", err)
	}
	if _, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
		ApprovalID: grant.ID, UserID: owner, ServerID: server.ID, GrantKind: "term", Now: now.Add(5 * time.Minute),
	}); !errors.Is(err, store.ErrGrantUnavailable) {
		t.Fatalf("lookup after revoke = %v, want ErrGrantUnavailable", err)
	}
	if _, err := admins.RevokeGrant(ctx, store.RevokeGrantParams{
		ApprovalID: grant.ID, GrantKind: "term", RevokedBy: approver.ID, Now: now.Add(5 * time.Minute),
	}); !errors.Is(err, store.ErrGrantUnavailable) {
		t.Fatalf("duplicate revoke = %v, want ErrGrantUnavailable", err)
	}
}

// TestExpirePendingWritesOutboxInTx 覆盖第 4 轮走查 medium：pending 审批
// TTL 过期必须与 approval.expired 的 audit_outbox 同事务提交，而不是先
// 裸 UPDATE 再走进程内队列。此处验证真实 pgstore 上两条事实同时落库
// （状态 expired + outbox 载荷），worker 尚未处理也能看到。
func TestExpirePendingWritesOutboxInTx(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	now := time.Now().UTC()
	ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "console", Command: "uptime", RiskLevel: "safe",
		ExpiresAt: now.Add(-time.Minute), CreatedAt: now.Add(-2 * time.Minute),
		RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := approvals.NewService(testDB, nil, time.Hour, time.Now, nil)
	n, err := svc.Expire(ctx, now)
	if err != nil || n != 1 {
		t.Fatalf("Expire = %d, %v, want 1", n, err)
	}
	stored, err := testDB.Approvals().Get(ctx, ap.ID)
	if err != nil || stored.Status != store.ApprovalExpired {
		t.Fatalf("status = %q, %v, want expired", stored.Status, err)
	}

	outbox := store.OutboxOf(testDB)
	if outbox == nil {
		t.Fatal("postgres store does not implement AuditOutboxStore")
	}
	entries, err := outbox.PendingAuditOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	var perRow, aggregate int
	for _, entry := range entries {
		var payload store.CreateAuditParams
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatalf("outbox payload: %v", err)
		}
		if payload.Action != "approval.expired" {
			continue
		}
		if payload.ResourceID == ap.ID {
			perRow++
		} else if payload.ResourceID == "" {
			aggregate++
		}
	}
	if perRow != 1 || aggregate != 1 {
		t.Fatalf("outbox approval.expired per-row=%d aggregate=%d, want 1/1", perRow, aggregate)
	}
}

// TestUsersRoleDefaultIsLeastPrivilege 迁移 00013：绕过应用直接 INSERT
// users 时默认角色是 auditor（失败关闭），不会静默获得 execute:write。
func TestUsersRoleDefaultIsLeastPrivilege(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	if _, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "admin", PasswordHash: "$2a$12$rbacadmin", Role: store.RoleAdmin, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	var role string
	if err := testDB.pool.QueryRow(ctx,
		`INSERT INTO users (username, password_hash) VALUES ('default-role', 'x') RETURNING role`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != "auditor" {
		t.Fatalf("default role = %q, want auditor", role)
	}
}

// TestAuditOutboxRoundTrip 契约 12.3 第 19 条：业务事务写入 outbox、worker
// 读取后标记 processed；未实现 outbox 时审计只能异步入队（旧缺陷）。
func TestAuditOutboxRoundTrip(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	outbox := store.OutboxOf(testDB)
	if outbox == nil {
		t.Fatal("postgres store does not implement AuditOutboxStore")
	}
	payload := []byte(`{"Action":"user.create","ActorType":"user","Detail":{}}`)
	err := testDB.WithTx(ctx, func(tx store.Store) error {
		txOutbox := store.OutboxOf(tx)
		if txOutbox == nil {
			t.Fatal("transaction store does not implement AuditOutboxStore")
		}
		return txOutbox.EnqueueAuditOutbox(ctx, payload, time.Now().UTC())
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := outbox.PendingAuditOutbox(ctx, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("pending = %d, %v", len(entries), err)
	}
	if err := outbox.ProcessAuditOutbox(ctx, []int64{entries[0].ID}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	after, err := outbox.PendingAuditOutbox(ctx, 10)
	if err != nil || len(after) != 0 {
		t.Fatalf("pending after process = %d, %v", len(after), err)
	}
}

// TestListAvailableGrantsScopedToUser 覆盖第 2 轮走查 low 的 store 侧：
// GET /api/term|rdp/grants 只返回本人有效授权（00017：approved + 未撤销 +
// 未过期，含 grant_expires_at=NULL 的永久授权），别人的授权一条都不能出现
// （授权是个人凭据）；管理员视图（ListAllGrants）返回全部用户的有效授权。
func TestListAvailableGrantsScopedToUser(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	other, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-other", PasswordHash: "$2a$12$rbacother",
		Role: store.RoleOperator, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	approver, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-approver2", PasswordHash: "$2a$12$rbacapprover2",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-grant", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	grants := store.GrantStoreOf(testDB)
	if grants == nil {
		t.Fatal("postgres approval store does not implement GrantStore")
	}

	create := func(userID, kind string, expires *time.Time, approve bool) store.Approval {
		t.Helper()
		k := kind
		ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
			Source: "terminal", ServerID: &server.ID, ServerName: server.Name,
			Command: "", RiskLevel: "safe", GrantKind: &k, GrantExpiresAt: expires,
			ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now, RequestedBy: userID,
		})
		if err != nil {
			t.Fatalf("create grant: %v", err)
		}
		if approve {
			// 第 11 轮走查 high：现在批准过期审批会被 DB 兜底拒绝。这里若要
			// 构造「批准后授权已过期」的历史行，决策时刻必须落在 expires_at
			// 之前（模拟真实的时间推进），而不是在当前时刻批准一条过期行。
			decidedAt := now
			if expires != nil && !expires.After(now) {
				decidedAt = expires.Add(-time.Second)
			}
			decided, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
				ID: ap.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: decidedAt,
			})
			if err != nil {
				t.Fatalf("approve grant: %v", err)
			}
			return decided
		}
		return ap
	}

	// 00017：新批准的授权 GrantExpiresAt=NULL（永久）；ownerExpired 模拟
	// 00017 前的历史行（带过期时间且已过）。
	ownerTerm := create(owner, "term", nil, true)
	ownerRdp := create(owner, "rdp", grantExpiresPtr(now.Add(10*time.Minute)), true)
	ownerPending := create(owner, "term", nil, false)                                         // 未批准 → 不可见
	ownerExpired := create(owner, "term", grantExpiresPtr(now.Add(-time.Minute)), true)       // 已过期 → 不可见
	otherApproved := create(other.ID, "term", grantExpiresPtr(now.Add(20*time.Minute)), true) // 他人 → 不可见
	if ownerPending.Status != store.ApprovalPending || ownerExpired.Status != store.ApprovalApproved {
		t.Fatalf("fixture status = %s / %s", ownerPending.Status, ownerExpired.Status)
	}

	// term 过滤：只有本人那条，且最先到期的排前面（rdp 不在 term 结果里）。
	items, err := grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{
		UserID: owner, GrantKind: "term", Now: now, Limit: 50,
	})
	if err != nil {
		t.Fatalf("list term: %v", err)
	}
	if len(items) != 1 || items[0].ID != ownerTerm.ID {
		t.Fatalf("term grants = %+v, want only %s", items, ownerTerm.ID)
	}

	// 不过滤类型：本人两条，按到期时间升序（rdp 更早到期）。
	items, err = grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{
		UserID: owner, Now: now, Limit: 50,
	})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(items) != 2 || items[0].ID != ownerRdp.ID || items[1].ID != ownerTerm.ID {
		t.Fatalf("grants = %+v, want [rdp, term]", items)
	}
	for _, it := range items {
		if it.RequestedBy != owner {
			t.Fatalf("leaked grant %s of user %s", it.ID, it.RequestedBy)
		}
	}

	// 他人视角只有自己那条。
	items, err = grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{
		UserID: other.ID, Now: now, Limit: 50,
	})
	if err != nil {
		t.Fatalf("list other: %v", err)
	}
	if len(items) != 1 || items[0].ID != otherApproved.ID {
		t.Fatalf("other grants = %+v, want only %s", items, otherApproved.ID)
	}

	// requested_by 过滤 + 游标翻页：RequestedBy=owner 只返回本人两条
	//（ownerRdp+ownerTerm），limit=1 翻两页、页间不重叠且并集完整。
	//（这段必须在撤销段之前执行：撤销后 owner 只剩 ownerRdp 一条有效
	// 授权，翻不出两页。）
	admins := store.GrantAdminStoreOf(testDB)
	if admins == nil {
		t.Fatal("postgres approval store does not implement GrantAdminStore")
	}
	page, err := admins.ListAllGrants(ctx, store.ListAvailableGrantsParams{
		Now: now, Limit: 1, RequestedBy: owner,
	})
	if err != nil {
		t.Fatalf("list all by user: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("paged page = total %d items %d cursor %q, want total 2 / 1 item / cursor set",
			page.Total, len(page.Items), page.NextCursor)
	}
	page2, err := admins.ListAllGrants(ctx, store.ListAvailableGrantsParams{
		Now: now, Limit: 1, RequestedBy: owner, Cursor: page.NextCursor,
	})
	if err != nil {
		t.Fatalf("list all page 2: %v", err)
	}
	if len(page2.Items) != 1 || page2.NextCursor != "" || page2.Total != 2 {
		t.Fatalf("page2 = items %d cursor %q total %d, want 1 / empty / 2",
			len(page2.Items), page2.NextCursor, page2.Total)
	}
	if page.Items[0].ID == page2.Items[0].ID {
		t.Fatalf("cursor pages overlap: %v / %v", page.Items, page2.Items)
	}
	both := map[string]bool{page.Items[0].ID: true, page2.Items[0].ID: true}
	if !both[ownerRdp.ID] || !both[ownerTerm.ID] {
		t.Fatalf("cursor pages miss rows: %v / %v, want %s + %s",
			page.Items, page2.Items, ownerRdp.ID, ownerTerm.ID)
	}

	// 撤销后从列表消失（00017：撤销是即时生效的唯一事实源，服务端不接受
	// 前端缓存；消费概念已移除，改为管理员撤销路径）。
	if _, err := admins.RevokeGrant(ctx, store.RevokeGrantParams{
		ApprovalID: ownerTerm.ID, GrantKind: "term", RevokedBy: approver.ID, Now: now,
	}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	items, err = grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{
		UserID: owner, GrantKind: "term", Now: now, Limit: 50,
	})
	if err != nil || len(items) != 0 {
		t.Fatalf("after revoke term grants = %+v, err = %v", items, err)
	}

	// 管理员视图（ListAllGrants）：UserID 为空时看到全部用户的有效授权
	//（含他人），撤销后的行不出现；返回满足条件的总数。
	page, err = admins.ListAllGrants(ctx, store.ListAvailableGrantsParams{Now: now, Limit: 50})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	seen := map[string]bool{}
	for _, it := range page.Items {
		seen[it.ID] = true
		if it.RequestedBy != owner && it.RequestedBy != other.ID {
			t.Fatalf("unexpected requester %q in admin list", it.RequestedBy)
		}
	}
	if !seen[ownerRdp.ID] || !seen[otherApproved.ID] || seen[ownerTerm.ID] {
		t.Fatalf("admin list = %+v, want ownerRdp+otherApproved without revoked", page.Items)
	}
	if page.Total != 2 {
		t.Fatalf("admin total = %d, want 2 (ownerRdp+otherApproved)", page.Total)
	}

	// 参数校验：空用户 / 非法 kind / 超上限。
	if _, err := grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{Now: now}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("empty user = %v, want ErrInvalid", err)
	}
	if _, err := grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{
		UserID: owner, GrantKind: "ssh", Now: now,
	}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("bad kind = %v, want ErrInvalid", err)
	}
	if _, err := grants.ListAvailableGrants(ctx, store.ListAvailableGrantsParams{
		UserID: owner, Now: now, Limit: 201,
	}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("limit 201 = %v, want ErrInvalid", err)
	}
}

// grantExpiresPtr 是集成测试夹具的可空时间 helper（nil → grant_expires_at=NULL）。
func grantExpiresPtr(t time.Time) *time.Time { return &t }

// TestConsumedHistoricalGrantsNotRewritten 覆盖 00017 升级路径（评审实测
// 发现的审计洪峰）：consumed_at 非空的行是单次消费时代「已用完」的历史
// 授权，升级后必须保持原样——
//   - 不被过期扫描（ExpireStaleGrants）改写（哪怕 grant_expires_at 已过）；
//   - 不被账号收敛（ExpireApprovedGrantsByUser）改写（哪怕用户被停用）；
//   - 不被「有效授权」查找（ConsumeGrant）再次命中（升级前 30 分钟内已
//     消费的旧授权不得在升级后复活）。
func TestConsumedHistoricalGrantsNotRewritten(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	approver, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-approver3", PasswordHash: "$2a$12$rbacapprover3",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-consumed", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 时间戳统一截到微秒：pg timestamp(6) 只存微秒，末尾断言用
	// DecidedAt.Equal 与写库时刻做严格相等，纳秒尾数会被驱动截掉造成
	// 伪失败（decided_at 本身并未被改写）。
	now := time.Now().UTC().Truncate(time.Microsecond)
	kind := "term"
	// 模拟 00017 前的历史行：已批准、已消费（consumed_at 非空）、已过有效期。
	history, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "terminal", ServerID: &server.ID, ServerName: server.Name,
		Command: "", RiskLevel: "safe", GrantKind: &kind,
		ExpiresAt: now.Add(30 * time.Minute), CreatedAt: now.Add(-time.Hour), RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: history.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// 直接 UPDATE 注入消费与过期状态（单次消费时代的形态；应用层不再写
	// consumed_at，这是存量数据模拟）。
	if _, err := testDB.pool.Exec(ctx, `
		UPDATE approvals
		SET consumed_at = $2, grant_expires_at = $3
		WHERE id = $1::uuid`,
		history.ID, now.Add(-50*time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	grants := store.GrantStoreOf(testDB)
	// 查找不可用：已消费的历史行不复活。
	if _, err := grants.ConsumeGrant(ctx, store.ConsumeGrantParams{
		UserID: owner, ServerID: server.ID, GrantKind: "term", Now: now,
	}); !errors.Is(err, store.ErrGrantUnavailable) {
		t.Fatalf("consume consumed history = %v, want ErrGrantUnavailable", err)
	}

	// 过期扫描不改写：扫描只收敛「未消费」的过期行，且返回空集。
	if _, err := store.GrantExpiryStoreOf(testDB).ExpireStaleGrants(ctx, now, 200); err != nil {
		t.Fatalf("expire stale grants: %v", err)
	}
	// 账号收敛不改写：停用场景下已消费的历史行保持 approved/consumed。
	if _, err := store.RevokeStoreOf(testDB).ExpireApprovedGrantsByUser(ctx, owner, "rbac:user_revoked", now); err != nil {
		t.Fatalf("expire approved grants: %v", err)
	}

	stored, err := testDB.Approvals().Get(ctx, history.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != store.ApprovalApproved {
		t.Fatalf("consumed history status = %s, want approved（存量已消费行保持原样）", stored.Status)
	}
	if stored.ConsumedAt == nil || stored.DecidedAt == nil ||
		!stored.DecidedAt.Equal(utc(now.Add(-time.Hour))) {
		t.Fatalf("consumed history rewritten: consumed_at=%v decided_at=%v（不得覆盖批准时刻）",
			stored.ConsumedAt, stored.DecidedAt)
	}
}

// TestDecideRejectsExpiredApproval 第 11 轮走查 high：Decide 的 UPDATE 自带
// expires_at > decided_at（DB 兜底）。sweeper 尚未收敛的过期 pending 行
// 不能被批准/拒绝，状态保持 pending 交给 sweeper；系统 expired 迁移
// （Cancel/重启收敛）不受 TTL 限制。
func TestDecideRejectsExpiredApproval(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	decider, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-ttl-decider", PasswordHash: "$2a$12$rbacttldecider",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "console", Command: "uptime", RiskLevel: "safe", Reason: "r",
		ExpiresAt: now.Add(-time.Minute), CreatedAt: now.Add(-2 * time.Minute),
		RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: ap.ID, Status: store.ApprovalApproved, DecidedBy: decider.ID, DecidedAt: now,
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("decide expired = %v, want ErrConflict", err)
	}
	got, err := testDB.Approvals().Get(ctx, ap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.ApprovalPending || got.DecidedBy != nil {
		t.Fatalf("expired decide changed row: status=%s decided_by=%v", got.Status, got.DecidedBy)
	}

	// 系统 expired 迁移不受 TTL 限制（Cancel/重启收敛走同一 Decide）。
	expired, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: ap.ID, Status: store.ApprovalExpired, Note: "server_shutting_down", DecidedAt: now,
	})
	if err != nil || expired.Status != store.ApprovalExpired {
		t.Fatalf("system expire = (%+v, %v)", expired, err)
	}
}
