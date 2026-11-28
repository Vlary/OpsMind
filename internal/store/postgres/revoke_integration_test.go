package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"aiops/internal/rbacops"
	"aiops/internal/store"
)

// TestRevokePendingByUserIntegration 覆盖契约 12.3 第 15/22 条的 SQL 路径：
// 停用/吊销账号时，pending 审批 → expired、approved-but-unconsumed grant →
// expired、awaiting_approval tool_call → expired/APPROVAL_CANCELLED、
// batch awaiting_approval → cancelled 并重算 job。
//
// 这是评审 high 的核心回归：修复前账号重新启用后旧审批仍可被批准并触发
// 执行（实测 ssh_exec 走到了执行段）。
func TestRevokePendingByUserIntegration(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	approver, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-revoke-approver", PasswordHash: "$2a$12$rbacapprover",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-revoke", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	convID := mustConversation(t, owner)
	now := time.Now().UTC()

	// 1) chat 审批 + awaiting_approval tool_call。
	turnID := uuid.NewString()
	tc, err := testDB.ToolCalls().Create(ctx, store.CreateToolCallParams{
		ConversationID: convID, TurnID: turnID, ProviderCallID: "call-1",
		Name: "ssh_exec", Arguments: []byte(`{"command":"systemctl restart nginx"}`),
		RiskLevel: "needs_approval", Status: store.ToolAwaitingApproval, StartedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	pendingChat, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		ConversationID: &convID, ToolCallID: &tc.ID, Source: "chat",
		ServerID: &server.ID, ServerName: server.Name, Command: "systemctl restart nginx",
		RiskLevel: "needs_approval", ExpiresAt: now.Add(time.Hour), CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2) 已批准的 terminal grant（00017：新批准的授权永久可用，
	// grant_expires_at=NULL——账号收敛必须同样覆盖永久授权）。
	kind := "term"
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

	// 3) batch awaiting_approval 台。
	job, err := testDB.BatchJobs().Create(ctx, store.CreateBatchJobParams{
		Description: "revoke", Command: "uptime", ServerIDs: []string{server.ID},
		Source: store.BatchSourceConsole, CreatedBy: &owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	batchApproval, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "batch", ServerID: &server.ID, ServerName: server.Name,
		Command: "uptime", RiskLevel: "needs_approval",
		ExpiresAt: now.Add(time.Hour), CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.BatchJobs().CreateResult(ctx, store.CreateBatchResultParams{
		BatchJobID: job.ID, ServerID: server.ID, RiskLevel: "needs_approval",
		ApprovalID: &batchApproval.ID, Status: store.BatchResultAwaitingApproval,
	}); err != nil {
		t.Fatal(err)
	}

	// 执行吊销收敛（HTTP handler 在同一事务内调用的同一函数）。
	if err := testDB.WithTx(ctx, func(tx store.Store) error {
		return rbacops.RevokePending(ctx, tx, owner, now)
	}); err != nil {
		t.Fatalf("RevokePending: %v", err)
	}

	got, err := testDB.Approvals().Get(ctx, pendingChat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.ApprovalExpired || got.Note != rbacops.NoteUserRevoked {
		t.Fatalf("chat approval = %s / %q, want expired / %s", got.Status, got.Note, rbacops.NoteUserRevoked)
	}
	// DB 层拦截：重新启用后旧审批也不能被批准。
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: pendingChat.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: now,
	}); err == nil {
		t.Fatal("revoked approval must not be decidable")
	}
	tcRow, err := testDB.ToolCalls().ByID(ctx, tc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tcRow.Status != store.ToolExpired || tcRow.ErrorCode != "APPROVAL_CANCELLED" {
		t.Fatalf("tool call = %s / %s, want expired / APPROVAL_CANCELLED", tcRow.Status, tcRow.ErrorCode)
	}
	grantRow, err := testDB.Approvals().Get(ctx, grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	if grantRow.Status != store.ApprovalExpired {
		t.Fatalf("approved grant after revoke = %s, want expired（含 00017 永久授权）", grantRow.Status)
	}
	// 已收敛 grant 不再可查找。
	if _, err := store.GrantStoreOf(testDB).ConsumeGrant(ctx, store.ConsumeGrantParams{
		ApprovalID: grant.ID, UserID: owner, ServerID: server.ID, GrantKind: "term", Now: now,
	}); err == nil {
		t.Fatal("converged grant must not be lookable")
	}

	batchJob, results, err := testDB.BatchJobs().Get(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Status != store.BatchResultCancelled {
		t.Fatalf("batch results = %+v, want cancelled", results)
	}
	if batchJob.Status != store.BatchPartial {
		t.Fatalf("batch job status = %s, want partial", batchJob.Status)
	}
	// 再次收敛必须幂等（无待处理行时返回 0 且不报错）。
	if err := testDB.WithTx(ctx, func(tx store.Store) error {
		return rbacops.RevokePending(ctx, tx, owner, now)
	}); err != nil {
		t.Fatalf("second RevokePending: %v", err)
	}

	// 走查第 3 轮 high：收敛动作必须留下审计，审计员才能证明授权是被系统
	// 作废而不是丢失。outbox 由独立 worker 追加，直接读 outbox 载荷断言。
	approvalExpired := outboxPayloadActions(t, "approval.expired")
	if approvalExpired[pendingChat.ID] != 1 {
		t.Fatalf("approval.expired rows for %s = %d, want 1 (outbox=%v)",
			pendingChat.ID, approvalExpired[pendingChat.ID], approvalExpired)
	}
	grantExpired := outboxPayloadActions(t, "terminal.grant_expired")
	// 已批准未消费的 grant 与 pending 的 grant 各一行（本用例只造了 approved 那条）。
	if grantExpired[grant.ID] != 1 {
		t.Fatalf("terminal.grant_expired rows for %s = %d, want 1 (outbox=%v)",
			grant.ID, grantExpired[grant.ID], grantExpired)
	}
}

// TestRevokePendingByUserBatchBeyondLimit 覆盖收敛 UPDATE 的分批不变量
// （契约 12.3 第 19 条「任何状态被系统改了但没有对应审计的收敛都视为缺陷」）：
// 单轮至多改 store.RevokeBatchSize 行且 LIMIT 在修改数据的 candidate CTE 内
// （「本轮改掉的行」与返回行严格一致），调用方在同一事务内按批循环。造
// RevokeBatchSize+1 条 pending 审批，断言全部收敛为 expired 且每一行都有
// 恰好一条 approval.expired——修复前 LIMIT 在外层会把全部行改成 expired
// 却只返回前 500 行，第 501 行永远漏审（下一轮已不是 pending）。
func TestRevokePendingByUserBatchBeyondLimit(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	now := time.Now().UTC()
	convID := mustConversation(t, owner)

	count := store.RevokeBatchSize + 1
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
			ConversationID: &convID, Source: "chat", Command: "uptime",
			RiskLevel: "safe", ExpiresAt: now.Add(time.Hour), CreatedAt: now,
			RequestedBy: owner,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ap.ID)
	}

	if err := testDB.WithTx(ctx, func(tx store.Store) error {
		return rbacops.RevokePending(ctx, tx, owner, now)
	}); err != nil {
		t.Fatalf("RevokePending: %v", err)
	}

	// 全部行收敛为 expired（包括单批上限之外的那条）。
	for _, id := range ids {
		got, err := testDB.Approvals().Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != store.ApprovalExpired || got.Note != rbacops.NoteUserRevoked {
			t.Fatalf("approval %s = %s/%q, want expired/%s", id, got.Status, got.Note, rbacops.NoteUserRevoked)
		}
	}
	// 每一行都有恰好一条收敛审计（跨批的行不得漏审）。
	expired := outboxPayloadActions(t, "approval.expired")
	for _, id := range ids {
		if expired[id] != 1 {
			t.Fatalf("approval.expired rows for %s = %d, want 1 (outbox=%v)", id, expired[id], expired)
		}
	}
}

// TestRevokePendingDirectAuditAppendsChain 覆盖主机侧离线路径：CLI 没有
// 常驻 worker，若只写 outbox，`aiops admin reset` 返回后审计页仍看不到
// 收敛记录。RevokePendingDirectAudit 必须在同一事务内直接追加
// audit_logs 哈希链（契约 12.3 第 19 条「命令返回时审计已可查」）。
func TestRevokePendingDirectAuditAppendsChain(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	now := time.Now().UTC()
	convID := mustConversation(t, owner)
	ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		ConversationID: &convID, Source: "console", Command: "systemctl restart nginx",
		RiskLevel: "needs_approval", ExpiresAt: now.Add(time.Hour), CreatedAt: now,
		RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	kind := "term"
	expires := now.Add(30 * time.Minute)
	grant, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "terminal", ServerName: "web-1",
		RiskLevel: "safe", GrantKind: &kind, GrantExpiresAt: &expires,
		ExpiresAt: expires, CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := testDB.WithTx(ctx, func(tx store.Store) error {
		return rbacops.RevokeSessionsAndAuthorizations(ctx, tx, owner, now)
	}); err != nil {
		t.Fatalf("RevokeSessionsAndAuthorizations: %v", err)
	}

	// 审计必须立即可查（不依赖 worker）。
	rows, _, err := testDB.AuditLogs().List(ctx, store.AuditFilter{Action: "approval.expired", Limit: 10})
	if err != nil {
		t.Fatalf("list approval.expired: %v", err)
	}
	if len(rows) != 1 || rows[0].ResourceID != ap.ID {
		t.Fatalf("approval.expired rows = %+v, want one for %s", rows, ap.ID)
	}
	var detail map[string]any
	if err := json.Unmarshal(rows[0].Detail, &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail["reason"] != rbacops.NoteUserRevoked {
		t.Fatalf("detail.reason = %v, want %s", detail["reason"], rbacops.NoteUserRevoked)
	}
	if rows[0].Hash == "" || rows[0].PrevHash == "" {
		t.Fatalf("audit row must carry hash chain fields: %+v", rows[0])
	}

	grantRows, _, err := testDB.AuditLogs().List(ctx, store.AuditFilter{Action: "terminal.grant_expired", Limit: 10})
	if err != nil {
		t.Fatalf("list terminal.grant_expired: %v", err)
	}
	if len(grantRows) != 1 || grantRows[0].ResourceID != grant.ID {
		t.Fatalf("terminal.grant_expired rows = %+v, want one for %s", grantRows, grant.ID)
	}
	// 收敛审计不得走 outbox（离线路径直接追加哈希链，没有 worker 消费）。
	// 注意 Create 本身仍会写 outbox（approval.created / grant_requested），
	// 同一库里也可能有其它用例的残留行——只断言本次两条审批 ID。
	if got := outboxPayloadActions(t, "approval.expired")[ap.ID]; got != 0 {
		t.Fatalf("offline path must not enqueue approval.expired outbox row for %s, got %d", ap.ID, got)
	}
	if got := outboxPayloadActions(t, "terminal.grant_expired")[grant.ID]; got != 0 {
		t.Fatalf("offline path must not enqueue terminal.grant_expired outbox row for %s, got %d", grant.ID, got)
	}
}

// outboxPayloadActions 按 action 统计 audit_outbox 中未处理载荷的 resource_id。
// 与 rbacops 的事务内写入同源（未处理即代表本次事务已提交）。
//
// PendingAuditOutbox 单次钳制 500 行（防 OOM），收敛批次可能超过一批
// （RevokeBatchSize+1），从那里读会把第 501 行误报成漏审；这里按 id
// keyset 直接分批读全未处理行。不走 ProcessAuditOutbox 前进游标——
// 同一用例会对多个 action 反复统计，标记 processed 会清空后续读取。
func outboxPayloadActions(t *testing.T, action string) map[string]int {
	t.Helper()
	out := map[string]int{}
	ctx := context.Background()
	var lastID int64
	for {
		rows, err := testDB.pool.Query(ctx, `
			SELECT id, payload FROM audit_outbox
			WHERE processed_at IS NULL AND id > $1
			ORDER BY id ASC LIMIT 500`, lastID)
		if err != nil {
			t.Fatalf("pending outbox: %v", err)
		}
		var count int
		for rows.Next() {
			var id int64
			var payload []byte
			if err := rows.Scan(&id, &payload); err != nil {
				t.Fatalf("scan outbox: %v", err)
			}
			lastID = id
			count++
			// 载荷是 store.CreateAuditParams 的 JSON（字段名即 Go 字段名）。
			var audit store.CreateAuditParams
			if err := json.Unmarshal(payload, &audit); err != nil {
				t.Fatalf("outbox payload: %v", err)
			}
			if audit.Action == action {
				out[audit.ResourceID]++
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate outbox: %v", err)
		}
		rows.Close()
		if count < 500 {
			return out
		}
	}
}

// TestExpireStaleGrantsIntegration 覆盖走查第 3 轮 medium：已批准但已过
// grant_expires_at 的终端授权必须收敛为 expired（note=grant_expired），
// 而不是永远停在 approved 由前端临时推算。
func TestExpireStaleGrantsIntegration(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	approver, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-grant-approver", PasswordHash: "$2a$12$rbacgrant",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-stale-grant", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mkGrant := func(kind string, expires time.Time) store.Approval {
		grant, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
			Source: "terminal", ServerID: &server.ID, ServerName: server.Name,
			Command: "", RiskLevel: "safe", GrantKind: &kind, GrantExpiresAt: &expires,
			ExpiresAt: expires, CreatedAt: now, RequestedBy: owner,
		})
		if err != nil {
			t.Fatal(err)
		}
		decidedAt := now
		if expires.After(now) {
			decidedAt = now
		} else {
			// 第 11 轮走查 high：当前时刻批准过期授权会被 TTL 兜底拒绝；
			// 构造「批准后已过期」的历史行时把决策时刻放在 expires_at 之前。
			decidedAt = expires.Add(-time.Second)
		}
		if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
			ID: grant.ID, Status: store.ApprovalApproved, DecidedBy: approver.ID, DecidedAt: decidedAt,
		}); err != nil {
			t.Fatal(err)
		}
		return grant
	}
	// 开发库上可能同时跑着 app 实例（后台 grant 收敛器按真实时钟扫描）。
	// stale 行若直接用「过去」的 grant_expires_at，会在本测试读取前被外部
	// 收敛器置为 expired，ExpireStaleGrants 便返回 0 行（实测偶发）。
	// 改用「真实时钟仍在未来、但传给函数的 now 已过」的 expires_at 隔离外部
	// 扫描器：被测语义（grant_expires_at <= now 才收敛）不变。
	staleExpires := now.Add(time.Hour)
	expireNow := staleExpires.Add(time.Minute)
	stale := mkGrant("term", staleExpires)
	fresh := mkGrant("rdp", now.Add(2*time.Hour))

	expiry := store.GrantExpiryStoreOf(testDB)
	if expiry == nil {
		t.Fatal("postgres approval store does not implement GrantExpiryStore")
	}
	var expired []store.Approval
	if err := testDB.WithTx(ctx, func(tx store.Store) error {
		rows, err := store.GrantExpiryStoreOf(tx).ExpireStaleGrants(ctx, expireNow, 200)
		expired = rows
		return err
	}); err != nil {
		t.Fatalf("ExpireStaleGrants: %v", err)
	}
	if len(expired) != 1 || expired[0].ID != stale.ID {
		t.Fatalf("expired rows = %+v, want only %s", expired, stale.ID)
	}

	got, err := testDB.Approvals().Get(ctx, stale.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.ApprovalExpired || got.Note != "grant_expired" {
		t.Fatalf("stale grant = %s / %q, want expired / grant_expired", got.Status, got.Note)
	}
	freshRow, err := testDB.Approvals().Get(ctx, fresh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if freshRow.Status != store.ApprovalApproved {
		t.Fatalf("fresh grant = %s, want approved (未到期不得收敛)", freshRow.Status)
	}
	// 过期后的历史行不可再查找（00017 查找语义；stale 行的过期时间仍在）。
	if _, err := store.GrantStoreOf(testDB).ConsumeGrant(ctx, store.ConsumeGrantParams{
		ApprovalID: stale.ID, UserID: owner, ServerID: server.ID, GrantKind: "term", Now: now,
	}); err == nil {
		t.Fatal("expired stale grant must not be lookable")
	}
	// 幂等：第二轮无待收敛行。
	var again []store.Approval
	if err := testDB.WithTx(ctx, func(tx store.Store) error {
		rows, err := store.GrantExpiryStoreOf(tx).ExpireStaleGrants(ctx, expireNow, 200)
		again = rows
		return err
	}); err != nil {
		t.Fatalf("second ExpireStaleGrants: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second sweep expired %d rows, want 0", len(again))
	}
}

// TestApproveBreakGlassIntegration：主机侧 break-glass 只批准 pending 行、
// 置 break_glass=true、decided_by 保持 NULL，重复批准返回 ErrConflict。
// （source 条件入库后，该路径只覆盖 chat 来源——主机命令审批只有 chat。）
func TestApproveBreakGlassIntegration(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-bg", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
		Source: "chat", ServerID: &server.ID, ServerName: server.Name,
		Command: "uptime", RiskLevel: "safe", ExpiresAt: now.Add(time.Hour),
		CreatedAt: now, RequestedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	bg := store.BreakGlassStoreOf(testDB)
	if bg == nil {
		t.Fatal("postgres approval store does not implement BreakGlassStore")
	}
	approved, err := bg.ApproveBreakGlass(ctx, ap.ID, "single admin recovery", now)
	if err != nil {
		t.Fatalf("ApproveBreakGlass: %v", err)
	}
	if approved.Status != store.ApprovalApproved || !approved.BreakGlass || approved.DecidedBy != nil {
		t.Fatalf("approved = %+v", approved)
	}
	if approved.Note != "single admin recovery" {
		t.Fatalf("note = %q", approved.Note)
	}
	if _, err := bg.ApproveBreakGlass(ctx, ap.ID, "again", now); err != store.ErrConflict {
		t.Fatalf("second break-glass = %v, want ErrConflict", err)
	}
}

// TestApproveBreakGlassRejectsNonChatSource：break-glass 只批 chat 来源
// （DB 层纵深防御，与应用层 internal/offline 的来源校验同口径）：pending
// 的 console/terminal 行即使 ID 正确也不得被批准成 break-glass，行保持
// pending 可走正常决策路径。
func TestApproveBreakGlassRejectsNonChatSource(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	server, err := testDB.Servers().Create(ctx, store.CreateServerParams{
		Name: "srv-bg-nonchat", Host: "h", Port: 22, Username: "u",
		Credentials: store.ServerCredentials{AuthMethod: store.AuthMethodPassword, PasswordEncrypted: "enc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	bg := store.BreakGlassStoreOf(testDB)
	if bg == nil {
		t.Fatal("postgres approval store does not implement BreakGlassStore")
	}
	for _, source := range []string{"console", "terminal", "batch"} {
		// approvals_terminal_grant_check 要求 terminal 行 grant_kind 非空：
		// 夹具必须先造出一条合法的 pending 授权行，才能验证它不会被
		// break-glass 批准（缺 kind 时 INSERT 直接被 CHECK 拒绝，测不到
		// 想测的拒绝路径）。
		params := store.CreateApprovalParams{
			Source: source, ServerID: &server.ID, ServerName: server.Name,
			Command: "uptime", RiskLevel: "safe", ExpiresAt: now.Add(time.Hour),
			CreatedAt: now, RequestedBy: owner,
		}
		if source == "terminal" {
			kind := "term"
			params.GrantKind = &kind
		}
		ap, err := testDB.Approvals().Create(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bg.ApproveBreakGlass(ctx, ap.ID, "must be rejected", now); err != store.ErrConflict {
			t.Fatalf("break-glass on source=%s = %v, want ErrConflict", source, err)
		}
		got, err := testDB.Approvals().Get(ctx, ap.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != store.ApprovalPending || got.BreakGlass {
			t.Fatalf("source=%s row = %s/break_glass=%v, want pending/false", source, got.Status, got.BreakGlass)
		}
	}
}

// mustConversation 创建一个归属 owner 的会话（approvals/tool_calls 的 FK）。
func mustConversation(t *testing.T, owner string) string {
	t.Helper()
	conv, err := testDB.Conversations().Create(context.Background(), store.CreateConversationParams{
		Title: "revoke-conv", UserID: owner,
	})
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	return conv.ID
}

// TestListExpiredPendingIntegration：到期扫描查询按 expires_at ASC、id ASC
// 的 keyset 游标分页返回「status=pending 且 expires_at <= now」的行
// （走查 medium：过期扫描的逐条审计明细来源必须覆盖全部到期行，不得
// 被「最新一页 pending」挤出）。与 ExpireStaleGrants 同一技巧隔离开发库
// 上可能同时在跑的外部收敛器：expires_at 在真实时钟的未来，扫描传过去
// 的 now。
func TestListExpiredPendingIntegration(t *testing.T) {
	cleanDB(t)
	ctx := context.Background()
	owner := rbacUserID(t)
	// 批准人必须与发起人不同：Decide 的 SoD 条件（approvals_sod_check）
	// 会拒绝自批，本用例只关心「approved 的到期行不进扫描结果」。
	decider, err := testDB.Users().Create(ctx, store.CreateUserParams{
		Username: "rbac-expiry-decider", PasswordHash: "$2a$12$rbacexpiry",
		Role: store.RoleApprover, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// 三条到期 pending（expires_at 互相错开保证全序）、一条未到期 pending、
	// 一条已批准（非 pending）的到期行——后两者都不得出现在结果里。
	mk := func(expires time.Time) store.Approval {
		ap, err := testDB.Approvals().Create(ctx, store.CreateApprovalParams{
			Source: "chat", Command: "uptime", RiskLevel: "safe",
			ExpiresAt: expires, CreatedAt: now, RequestedBy: owner,
		})
		if err != nil {
			t.Fatal(err)
		}
		return ap
	}
	scanNow := now.Add(time.Hour)
	oldest := mk(scanNow.Add(-3 * time.Minute))
	middle := mk(scanNow.Add(-2 * time.Minute))
	newest := mk(scanNow.Add(-time.Minute))
	future := mk(now.Add(2 * time.Hour))
	approved := mk(scanNow.Add(-time.Minute))
	if _, err := testDB.Approvals().Decide(ctx, store.DecideApprovalParams{
		ID: approved.ID, Status: store.ApprovalApproved, DecidedBy: decider.ID, DecidedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	scan := store.ExpiryScanStoreOf(testDB)
	if scan == nil {
		t.Fatal("postgres approval store does not implement ApprovalExpiryScanStore")
	}
	wantOrder := []string{oldest.ID, middle.ID, newest.ID}

	// 第一页 limit=2：前两条按 expires_at ASC，next 指向第三条。
	page1, next, err := scan.ListExpiredPending(ctx, scanNow, "", 2)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1) != 2 || page1[0].ID != wantOrder[0] || page1[1].ID != wantOrder[1] || next == "" {
		t.Fatalf("page1 = %v next=%q, want [%s %s] with next", ids(page1), next, wantOrder[0], wantOrder[1])
	}
	// 第二页：最后一条，next 为空（没有剩余）。
	page2, next2, err := scan.ListExpiredPending(ctx, scanNow, next, 2)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(page2) != 1 || page2[0].ID != wantOrder[2] || next2 != "" {
		t.Fatalf("page2 = %v next=%q, want [%s] without next", ids(page2), next2, wantOrder[2])
	}
	// 末页之后再翻：空页。空串游标在实现里表示从头第一页（合法语义），
	// 不能表达「末页之后」——用最后一行（page2 的 newest）的 keyset 游标。
	page3, next3, err := scan.ListExpiredPending(ctx, scanNow,
		encodeGrantCursor(page2[0].ExpiresAt, page2[0].ID), 2)
	if err != nil {
		t.Fatalf("page3: %v", err)
	}
	if len(page3) != 0 || next3 != "" {
		t.Fatalf("page3 = %v next=%q, want empty", ids(page3), next3)
	}
	// 未到期与已批准的行全程不得出现。
	for _, page := range [][]store.Approval{page1, page2, page3} {
		for _, ap := range page {
			if ap.ID == future.ID || ap.ID == approved.ID {
				t.Fatalf("row %s (future/approved) must not be listed", ap.ID)
			}
		}
	}
	// 非法游标映射 ErrInvalid（与 grant 游标同口径）。
	if _, _, err := scan.ListExpiredPending(ctx, scanNow, "not-a-cursor", 2); err != store.ErrInvalid {
		t.Fatalf("bad cursor = %v, want ErrInvalid", err)
	}
}

// ids 提取审批 ID 列表（断言输出用）。
func ids(items []store.Approval) []string {
	out := make([]string, 0, len(items))
	for _, ap := range items {
		out = append(out, ap.ID)
	}
	return out
}
