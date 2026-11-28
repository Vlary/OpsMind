// revoke_test.go 覆盖收敛循环的分批不变量（契约 12.3 第 19 条）：收敛
// UPDATE 单轮至多改 store.RevokeBatchSize 行（postgres 把 LIMIT 放进修改
// 数据的 candidate CTE），调用方必须循环直到不足一批——否则超出的行被改
// 成 expired 却拿不到审计，且下一轮已不匹配 WHERE、永远漏审。
//
// fake store 模拟 postgres 的分批语义（每轮只修改并返回至多
// RevokeBatchSize 行），不依赖数据库。
package rbacops

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"aiops/internal/store"
)

// fakeRevokeStore 是收敛路径需要的最小存储：审批表 + audit_outbox 收集。
// 嵌入 store.Store（nil）：未覆盖的方法在收敛路径不会被调用；BatchJobs
// 显式返回 nil（嵌入接口为 nil 时直接调用提升方法会 panic）。
type fakeRevokeStore struct {
	store.Store
	mu        sync.Mutex
	approvals map[string]store.Approval
	outbox    [][]byte
	// pendingCalls / grantsCalls 记录收敛方法的调用轮数（分批断言用）。
	pendingCalls int
	grantsCalls  int
}

func (f *fakeRevokeStore) WithTx(_ context.Context, fn func(store.Store) error) error {
	return fn(f)
}

func (f *fakeRevokeStore) Approvals() store.ApprovalStore { return fakeRevokeApprovals{f: f} }

func (f *fakeRevokeStore) BatchJobs() store.BatchJobStore { return nil }

func (f *fakeRevokeStore) EnqueueAuditOutbox(_ context.Context, payload []byte, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outbox = append(f.outbox, append([]byte(nil), payload...))
	return nil
}

func (f *fakeRevokeStore) PendingAuditOutbox(_ context.Context, limit int) ([]store.AuditOutboxEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.AuditOutboxEntry, 0, len(f.outbox))
	for i, p := range f.outbox {
		if len(out) >= limit {
			break
		}
		out = append(out, store.AuditOutboxEntry{ID: int64(i + 1), Payload: p})
	}
	return out, nil
}

func (f *fakeRevokeStore) ProcessAuditOutbox(_ context.Context, _ []int64, _ time.Time) error {
	return nil
}

func (f *fakeRevokeStore) LockAuditChain(_ context.Context) error { return nil }

// fakeRevokeApprovals 按真实 store 的分批契约收敛：每轮只修改并返回至多
// store.RevokeBatchSize 行（模拟 candidate CTE 先 LIMIT 再 UPDATE），
// 「本轮改掉的行」与「返回的行」严格一致；剩余行留给下一轮（仍匹配
// WHERE，因为本轮只改了取出的那批）。
type fakeRevokeApprovals struct {
	store.ApprovalStore
	f *fakeRevokeStore
}

// expireBatchLocked 取排序后前 limit 条匹配行，改状态并返回（调用方持锁）。
func (a fakeRevokeApprovals) expireBatchLocked(match func(store.Approval) bool, limit int, note string, at time.Time) []store.Approval {
	var ids []string
	for id, ap := range a.f.approvals {
		if match(ap) {
			ids = append(ids, id)
		}
	}
	// 固定排序模拟 SQL 的 ORDER BY id，分批结果可复现。
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]store.Approval, 0, len(ids))
	for _, id := range ids {
		ap := a.f.approvals[id]
		ap.Status = store.ApprovalExpired
		ap.Note = note
		t := at
		ap.DecidedAt = &t
		a.f.approvals[id] = ap
		out = append(out, ap)
	}
	return out
}

func (a fakeRevokeApprovals) ExpirePendingByUser(_ context.Context, userID, note string, now time.Time) ([]store.Approval, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	a.f.pendingCalls++
	return a.expireBatchLocked(func(ap store.Approval) bool {
		return ap.Status == store.ApprovalPending && ap.RequestedBy == userID
	}, store.RevokeBatchSize, note, now), nil
}

func (a fakeRevokeApprovals) ExpireApprovedGrantsByUser(_ context.Context, userID, note string, _ time.Time) ([]store.Approval, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	a.f.grantsCalls++
	return a.expireBatchLocked(func(ap store.Approval) bool {
		return ap.Source == "terminal" && ap.Status == store.ApprovalApproved && ap.RequestedBy == userID
	}, store.RevokeBatchSize, note, time.Time{}), nil
}

func (a fakeRevokeApprovals) Create(_ context.Context, p store.CreateApprovalParams) (store.Approval, error) {
	return store.Approval{}, store.ErrNotFound
}

func (a fakeRevokeApprovals) Get(_ context.Context, _ string) (store.Approval, error) {
	return store.Approval{}, store.ErrNotFound
}

func (a fakeRevokeApprovals) List(_ context.Context, _ string, _ store.ApprovalStatus, _ int) ([]store.Approval, error) {
	return nil, nil
}

func (a fakeRevokeApprovals) Decide(_ context.Context, _ store.DecideApprovalParams) (store.Approval, error) {
	return store.Approval{}, store.ErrNotFound
}

func (a fakeRevokeApprovals) Expire(_ context.Context, _ time.Time) (int64, error) {
	return 0, nil
}

// outboxActions 按 action 统计 outbox 载荷的 resource_id（载荷是
// store.CreateAuditParams 的 JSON，与生产 audit.OutboxPayload 同源）。
func outboxActions(t *testing.T, f *fakeRevokeStore, action string) map[string]int {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for _, p := range f.outbox {
		var payload store.CreateAuditParams
		if err := json.Unmarshal(p, &payload); err != nil {
			t.Fatalf("unmarshal outbox payload: %v", err)
		}
		if payload.Action == action {
			out[payload.ResourceID]++
		}
	}
	return out
}

// TestRevokePendingProcessesAllRowsBeyondBatchLimit 验证超过单批上限时
// 全部行都被收敛且逐行审计：501 条 pending 审批 + 502 条已批准 grant 各
// 跨两轮收敛（501/502 > RevokeBatchSize=500），每一行都必须有对应审计；
// 只收敛一轮（旧实现）会各漏掉 1/2 行且再也找不回来。
func TestRevokePendingProcessesAllRowsBeyondBatchLimit(t *testing.T) {
	st := &fakeRevokeStore{approvals: map[string]store.Approval{}}
	ctx := context.Background()

	const pendingCount = store.RevokeBatchSize + 1
	pendingIDs := make(map[string]struct{}, pendingCount)
	for i := 0; i < pendingCount; i++ {
		id := fmt.Sprintf("pending-%04d", i)
		st.approvals[id] = store.Approval{ID: id, Source: "chat", RequestedBy: "user-x", Status: store.ApprovalPending}
		pendingIDs[id] = struct{}{}
	}
	const grantCount = store.RevokeBatchSize + 2
	grantIDs := make(map[string]struct{}, grantCount)
	for i := 0; i < grantCount; i++ {
		id := fmt.Sprintf("grant-%04d", i)
		st.approvals[id] = store.Approval{ID: id, Source: "terminal", RequestedBy: "user-x", Status: store.ApprovalApproved}
		grantIDs[id] = struct{}{}
	}
	// 他人行不受影响。
	st.approvals["other-1"] = store.Approval{ID: "other-1", Source: "chat", RequestedBy: "user-y", Status: store.ApprovalPending}

	now := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	if err := st.WithTx(ctx, func(tx store.Store) error {
		return RevokePending(ctx, tx, "user-x", now)
	}); err != nil {
		t.Fatalf("RevokePending: %v", err)
	}

	if st.pendingCalls < 2 || st.grantsCalls < 2 {
		t.Fatalf("converge loops ran pending=%d grants=%d times, both must exceed 1 batch (>500 rows)",
			st.pendingCalls, st.grantsCalls)
	}
	// 全部行收敛为 expired（含跨轮的行）。
	st.mu.Lock()
	for id := range pendingIDs {
		if got := st.approvals[id].Status; got != store.ApprovalExpired {
			t.Fatalf("pending approval %s = %s, want expired", id, got)
		}
	}
	for id := range grantIDs {
		if got := st.approvals[id].Status; got != store.ApprovalExpired {
			t.Fatalf("approved grant %s = %s, want expired", id, got)
		}
	}
	if other := st.approvals["other-1"].Status; other != store.ApprovalPending {
		t.Fatalf("other user's approval = %s, want untouched", other)
	}
	st.mu.Unlock()

	// 每一行都有恰好一条审计：approval.expired 与 terminal.grant_expired。
	expired := outboxActions(t, st, ActionApprovalExpired)
	if len(expired) != len(pendingIDs) {
		t.Fatalf("approval.expired rows = %d, want %d（每行一条，不得漏审）", len(expired), len(pendingIDs))
	}
	for id := range pendingIDs {
		if expired[id] != 1 {
			t.Fatalf("approval.expired for %s = %d, want 1", id, expired[id])
		}
	}
	grantExpired := outboxActions(t, st, ActionGrantExpired)
	if len(grantExpired) != len(grantIDs) {
		t.Fatalf("terminal.grant_expired rows = %d, want %d", len(grantExpired), len(grantIDs))
	}
	for id := range grantIDs {
		if grantExpired[id] != 1 {
			t.Fatalf("terminal.grant_expired for %s = %d, want 1", id, grantExpired[id])
		}
	}
}
