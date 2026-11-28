// batch_handlers_test.go 覆盖 M3 批量任务 REST（契约 2.5/9.2）与 decide
// handler 的 batch 审批回填分支：创建→逐台分派（真 batchx.Service + 真
// approvals.Service + memStore/fakeSSH）、列表/详情轮询、取消、404/超限
// 错误映射。同时提供 memStore.BatchJobs() 的真实 fake（替换 M1 占位桩）。
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"aiops/internal/approvals"
	"aiops/internal/batchx"
	"aiops/internal/logx"
	"aiops/internal/sshx"
	"aiops/internal/store"
)

// ---------------------------------------------------------------------------
// memStore 的 BatchJobStore fake（状态挂包级 batchState，M1 monState 模式）
// ---------------------------------------------------------------------------

type batchFakeState struct {
	mu      sync.Mutex
	jobs    map[string]store.BatchJob
	results map[string][]store.BatchResult
	next    int
}

var batchState = &batchFakeState{jobs: map[string]store.BatchJob{}, results: map[string][]store.BatchResult{}}

func resetBatchState() {
	batchState = &batchFakeState{jobs: map[string]store.BatchJob{}, results: map[string][]store.BatchResult{}}
}

func (b *batchFakeState) agg(jobID string) (store.BatchJob, []store.BatchResult) {
	job := b.jobs[jobID]
	results := b.results[jobID]
	job.TotalCount = len(results)
	job.DoneCount = 0
	for _, r := range results {
		switch r.Status {
		case store.BatchResultExecuted, store.BatchResultFailed, store.BatchResultDenied,
			store.BatchResultExpired, store.BatchResultSkipped, store.BatchResultCancelled:
			job.DoneCount++
		}
	}
	return job, results
}

func (b *batchFakeState) Create(_ context.Context, p store.CreateBatchJobParams) (store.BatchJob, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := fmt.Sprintf("job-%d", b.next)
	job := store.BatchJob{
		ID: id, Description: p.Description, Command: p.Command,
		ServerIDs: append([]string{}, p.ServerIDs...), Source: p.Source,
		ConversationID: p.ConversationID, Status: store.BatchPending,
		TotalCount: len(p.ServerIDs), CreatedBy: p.CreatedBy,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	b.jobs[id] = job
	return job, nil
}

func (b *batchFakeState) Get(_ context.Context, id string) (store.BatchJob, []store.BatchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	job, ok := b.jobs[id]
	if !ok {
		return store.BatchJob{}, nil, store.ErrNotFound
	}
	job, results := b.agg(id)
	// 深拷贝（防共享底层数组与并发 FinishResult 的数据竞争，同 batchx fake）。
	out := make([]store.BatchResult, len(results))
	copy(out, results)
	return job, out, nil
}

func (b *batchFakeState) List(_ context.Context, limit int) ([]store.BatchJob, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]store.BatchJob, 0, len(b.jobs))
	for id := range b.jobs {
		job, _ := b.agg(id)
		out = append(out, job)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (b *batchFakeState) SetStatus(_ context.Context, id string, status store.BatchStatus, at time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	job, ok := b.jobs[id]
	if !ok {
		return store.ErrNotFound
	}
	job.Status = status
	job.UpdatedAt = at
	if status == store.BatchDone || status == store.BatchPartial || status == store.BatchFailed || status == store.BatchCancelled {
		fin := at
		job.FinishedAt = &fin
	}
	b.jobs[id] = job
	return nil
}

func (b *batchFakeState) CreateResult(_ context.Context, p store.CreateBatchResultParams) (store.BatchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	id := fmt.Sprintf("res-%d", b.next)
	r := store.BatchResult{
		ID: id, BatchJobID: p.BatchJobID, ServerID: p.ServerID,
		RiskLevel: p.RiskLevel, RuleID: p.RuleID, ApprovalID: p.ApprovalID,
		Status: p.Status, ErrorCode: p.ErrorCode,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	b.results[p.BatchJobID] = append(b.results[p.BatchJobID], r)
	return r, nil
}

func (b *batchFakeState) FinishResult(_ context.Context, p store.FinishBatchResultParams) (store.BatchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for jobID := range b.results {
		for i := range b.results[jobID] {
			if b.results[jobID][i].ID == p.ID {
				r := &b.results[jobID][i]
				r.Status = p.Status
				r.ExitCode = p.ExitCode
				r.Output = p.Output
				r.Truncated = p.Truncated
				r.ErrorCode = p.ErrorCode
				r.DurationMS = p.DurationMS
				r.UpdatedAt = p.FinishedAt
				return *r, nil
			}
		}
	}
	return store.BatchResult{}, store.ErrNotFound
}

// CancelAwaitingByUser 实现 store.BatchRevokeStore（账号吊销时的批量收敛）。
func (b *batchFakeState) CancelAwaitingByUser(_ context.Context, userID string, at time.Time) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var n int64
	for jobID, job := range b.jobs {
		if job.CreatedBy == nil || *job.CreatedBy != userID {
			continue
		}
		for i := range b.results[jobID] {
			r := &b.results[jobID][i]
			if r.Status != store.BatchResultAwaitingApproval {
				continue
			}
			r.Status = store.BatchResultCancelled
			r.UpdatedAt = at
			n++
		}
		hasNonTerminal, hasBad := false, false
		for _, r := range b.results[jobID] {
			switch r.Status {
			case store.BatchResultPending, store.BatchResultAwaitingApproval:
				hasNonTerminal = true
			case store.BatchResultFailed, store.BatchResultDenied,
				store.BatchResultExpired, store.BatchResultSkipped, store.BatchResultCancelled:
				hasBad = true
			}
		}
		switch {
		case hasNonTerminal:
			job.Status = store.BatchRunning
		case hasBad:
			job.Status = store.BatchPartial
			fin := at
			job.FinishedAt = &fin
		default:
			job.Status = store.BatchDone
			fin := at
			job.FinishedAt = &fin
		}
		job.UpdatedAt = at
		b.jobs[jobID] = job
	}
	return n, nil
}

func (b *batchFakeState) ByApproval(_ context.Context, approvalID string) (store.BatchResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, results := range b.results {
		for _, r := range results {
			if r.ApprovalID != nil && *r.ApprovalID == approvalID {
				return r, nil
			}
		}
	}
	return store.BatchResult{}, store.ErrNotFound
}

// memStore 的 BatchJobs 装配（M1 占位桩的真实替换）。
func (m *memStore) BatchJobs() store.BatchJobStore { return batchState }

// ---------------------------------------------------------------------------
// 测试环境
// ---------------------------------------------------------------------------

func newBatchTestEnv(t *testing.T) (*gin.Engine, *Deps, *memStore, *fakeSSHExec) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	resetBatchState()
	st := newMemStore()
	// 批量审批的发起人（handler 取 user_id 写 batch_jobs.created_by）必须
	// 在 store 中存在且 enabled，decide 前的 recheck 才能通过。
	st.users["admin"] = store.User{
		ID: "user-1", Username: "admin", Role: store.RoleAdmin, Enabled: true,
		CreatedAt: time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC),
	}
	seedSecondAdmin(st)
	cipher := testCipherForMonitor(t)
	ssh := &fakeSSHExec{}
	log := logx.New(slog.LevelError)
	apSvc := approvals.NewService(st, nil, time.Minute, time.Now, log)
	batchSvc := batchx.NewService(batchx.ServiceConfig{}, st, apSvc, ssh, nil, cipher, nil, time.Now, log)
	d := &Deps{
		Store: st, Cipher: cipher, Approvals: apSvc, Batch: batchSvc, SSH: ssh,
		Clock: func() time.Time { return time.Now().UTC() },
	}
	r := gin.New()
	protected := r.Group("/api")
	protected.Use(withTestAdminIdentity())
	d.RegisterBatchRoutes(protected)
	return r, d, st, ssh
}

// addBatchServer 注册一台 Linux password 服务器（密文密码）。
// 复用 testCipherForMonitor 的固定密钥（与 Deps.Cipher 同源）。
func addBatchServer(t *testing.T, st *memStore, id string, autoExec bool) {
	t.Helper()
	enc, err := testCipherForMonitor(t).Encrypt("secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	st.mu.Lock()
	st.servers[id] = store.Server{
		ID: id, Name: id, OS: store.ServerOSLinux, Host: "127.0.0.1", Port: 22,
		Username: "root", AuthMethod: store.AuthMethodPassword,
		PasswordEncrypted: enc, AutoExecEnabled: autoExec,
	}
	st.mu.Unlock()
}

func postJSON(r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// postJSONAsApprover 以 approver 身份提交（审批职责分离：发起人不能
// 批准自己的批量任务）。
func postJSONAsApprover(r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(testIdentityHeader, string(store.RoleApprover))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func getJSON(r *gin.Engine, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// ---------------------------------------------------------------------------
// handler 测试
// ---------------------------------------------------------------------------

func TestBatchJobLifecycle(t *testing.T) {
	r, d, st, ssh := newBatchTestEnv(t)
	addBatchServer(t, st, "web-1", true)
	addBatchServer(t, st, "web-2", false)

	// 审批减负批起 safe 命令在 standard 档两台都直执行（不再逐台审批），生命
	// 周期（创建→分派→审批→回填→done）改用 needs_approval 命令验证——
	// standard 档 needs_approval 恒审批，auto_exec 与否都不例外。
	w := postJSON(r, "/api/batch/jobs", createBatchJobRequest{
		Description: "批量重启服务",
		Command:     "systemctl restart nginx",
		ServerIDs:   []string{"web-1", "web-2"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", w.Code, w.Body.String())
	}
	var job store.BatchJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatalf("job json: %v", err)
	}
	if job.TotalCount != 2 {
		t.Fatalf("total = %d", job.TotalCount)
	}
	// Dispatch 异步分派（REST 立即返回中间态）；轮询等待两台回填审批。
	deadline := time.Now().Add(5 * time.Second)
	var apIDs [2]*string
	for time.Now().Before(deadline) {
		w = getJSON(r, "/api/batch/jobs/"+job.ID)
		var detail struct {
			Results []store.BatchResult `json:"results"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &detail)
		if len(detail.Results) == 2 {
			for i := range detail.Results {
				if detail.Results[i].ServerID == "web-1" && detail.Results[i].ApprovalID != nil {
					apIDs[0] = detail.Results[i].ApprovalID
				}
				if detail.Results[i].ServerID == "web-2" && detail.Results[i].ApprovalID != nil {
					apIDs[1] = detail.Results[i].ApprovalID
				}
			}
		}
		if apIDs[0] != nil && apIDs[1] != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if apIDs[0] == nil || apIDs[1] == nil {
		t.Fatalf("5s 内未回填 awaiting_approval results")
	}
	if *apIDs[0] == *apIDs[1] {
		t.Fatal("two servers must get independent approvals")
	}
	if ssh.callCount() != 0 {
		t.Fatalf("ssh calls = %d, want 0（needs_approval standard 档不直执行）", ssh.callCount())
	}

	// 列表。
	w = getJSON(r, "/api/batch/jobs")
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d", w.Code)
	}
	var list struct {
		Items []store.BatchJob `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("list = %s err=%v", w.Body.String(), err)
	}

	// decide approve（batch 分支）：执行并回填该台。发起人是 user-1，
	// 职责分离要求由另一用户决定。
	for i, id := range []*string{apIDs[0], apIDs[1]} {
		ap, err := d.Approvals.Decide(context.Background(), approvals.DecideRequest{ApprovalID: *id, Approve: true, DecidedBy: "reviewer", Note: "", RequestID: "req"})
		if err != nil {
			t.Fatalf("decide %d: %v", i, err)
		}
		if err := d.Batch.OnApprovalDecided(context.Background(), ap, true); err != nil {
			t.Fatalf("OnApprovalDecided %d: %v", i, err)
		}
	}
	w = getJSON(r, "/api/batch/jobs/"+job.ID)
	var detail struct {
		Job     store.BatchJob      `json:"job"`
		Results []store.BatchResult `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatalf("detail json: %v", err)
	}
	if detail.Job.Status != store.BatchDone {
		t.Fatalf("after approve job = %q, want done", detail.Job.Status)
	}
	// 详情：逐台 results 可见且全部 executed（前端轮询入口的契约）。
	if len(detail.Results) != 2 {
		t.Fatalf("results = %d, want 2", len(detail.Results))
	}
	for _, res := range detail.Results {
		if res.Status != store.BatchResultExecuted {
			t.Fatalf("result[%s] = %q, want executed", res.ServerID, res.Status)
		}
	}
	if ssh.callCount() != 2 {
		t.Fatalf("ssh calls = %d, want 2（审批台执行）", ssh.callCount())
	}
}

// TestBatchJobSafeDirectExecution 审批减负批起 standard 档 safe 只读命令
// 直执行（auto_exec 与否都不逐台审批）——REST 创建 → 直执行 → done 的
// 分支此前在该文件没有任何覆盖（TestBatchJobLifecycle 改用 needs_approval
// 命令走审批链路）。同时锁定 results 数量、状态、risk_level 与免审批。
func TestBatchJobSafeDirectExecution(t *testing.T) {
	r, _, st, ssh := newBatchTestEnv(t)
	addBatchServer(t, st, "web-1", false)
	addBatchServer(t, st, "web-2", true)

	w := postJSON(r, "/api/batch/jobs", createBatchJobRequest{
		Description: "批量查看负载",
		Command:     "ls -la",
		ServerIDs:   []string{"web-1", "web-2"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", w.Code, w.Body.String())
	}
	var job store.BatchJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
		t.Fatalf("job json: %v", err)
	}
	if job.TotalCount != 2 {
		t.Fatalf("total = %d", job.TotalCount)
	}

	// Dispatch 异步直执行（REST 立即返回分派中间态）；轮询到 job 终态。
	deadline := time.Now().Add(5 * time.Second)
	var detail struct {
		Job     store.BatchJob      `json:"job"`
		Results []store.BatchResult `json:"results"`
	}
	for time.Now().Before(deadline) {
		w = getJSON(r, "/api/batch/jobs/"+job.ID)
		_ = json.Unmarshal(w.Body.Bytes(), &detail)
		if detail.Job.Status == store.BatchDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if detail.Job.Status != store.BatchDone {
		t.Fatalf("job = %q, want done（两台都直执行）", detail.Job.Status)
	}
	if len(detail.Results) != 2 {
		t.Fatalf("results = %d, want 2", len(detail.Results))
	}
	for _, res := range detail.Results {
		if res.Status != store.BatchResultExecuted {
			t.Fatalf("result[%s] = %q, want executed（safe 只读 standard 档直执行）", res.ServerID, res.Status)
		}
		if res.RiskLevel != "safe" {
			t.Fatalf("result[%s] risk_level = %q, want safe", res.ServerID, res.RiskLevel)
		}
		if res.ApprovalID != nil {
			t.Fatalf("result[%s] must not create approval, got %s", res.ServerID, *res.ApprovalID)
		}
	}
	if ssh.callCount() != 2 {
		t.Fatalf("ssh calls = %d, want 2（直执行）", ssh.callCount())
	}
}

func TestBatchJobCancelAwaitingApproval(t *testing.T) {
	r, _, st, _ := newBatchTestEnv(t)
	addBatchServer(t, st, "web-9", false)

	// needs_approval 命令（审批减负批起 safe 命令在 standard 档直执行，取消测试
	// 需要一审批台才能观察到 cancelled 结果）。
	w := postJSON(r, "/api/batch/jobs", createBatchJobRequest{
		Command: "systemctl restart nginx", ServerIDs: []string{"web-9"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d", w.Code)
	}
	var job store.BatchJob
	_ = json.Unmarshal(w.Body.Bytes(), &job)

	w = postJSON(r, "/api/batch/jobs/"+job.ID+"/cancel", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cancel = %d: %s", w.Code, w.Body.String())
	}
	var cancelled store.BatchJob
	_ = json.Unmarshal(w.Body.Bytes(), &cancelled)
	if cancelled.Status != store.BatchPartial {
		t.Fatalf("status = %q, want partial", cancelled.Status)
	}
	w = getJSON(r, "/api/batch/jobs/"+job.ID)
	var detail struct {
		Results []store.BatchResult `json:"results"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &detail)
	if detail.Results[0].Status != store.BatchResultCancelled {
		t.Fatalf("result = %q, want cancelled", detail.Results[0].Status)
	}
}

func TestBatchJobErrors(t *testing.T) {
	r, _, st, _ := newBatchTestEnv(t)
	ids := make([]string, 51)
	for i := range ids {
		ids[i] = "srv"
		addBatchServer(t, st, fmt.Sprintf("srv-%02d", i), true)
	}
	// 51 台 → 400 BATCH_TOO_MANY_TARGETS。
	w := postJSON(r, "/api/batch/jobs", createBatchJobRequest{Command: "ls", ServerIDs: ids})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("51 targets = %d", w.Code)
	}
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if e.Error.Code != "BATCH_TOO_MANY_TARGETS" {
		t.Fatalf("code = %q", e.Error.Code)
	}
	// 空 server_ids → 400 VALIDATION_FAILED。
	w = postJSON(r, "/api/batch/jobs", createBatchJobRequest{Command: "ls"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty ids = %d", w.Code)
	}
	// 不存在的 job → 404 BATCH_JOB_NOT_FOUND。
	w = getJSON(r, "/api/batch/jobs/job-999")
	if w.Code != http.StatusNotFound {
		t.Fatalf("get missing = %d", w.Code)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if e.Error.Code != "BATCH_JOB_NOT_FOUND" {
		t.Fatalf("code = %q", e.Error.Code)
	}
}

// TestBatchApprovalExecutionExitCode 走查回归（五期 Sprint5）：批量审批
// approve 后 decide 响应 execution.exit_code 必须始终存在（契约 8.9
// ApprovalExecution.exit_code 必填；通道失败约定 -1，对齐 console 路径
// containers_handlers 的口径）。此前通道失败时回填 ExitCode=nil 使键被
// 省略，前端 toast 插值出「退出码 undefined」（/batch 详情抽屉与对话
// batch_execute 深链两处复现）。
func TestBatchApprovalExecutionExitCode(t *testing.T) {
	// decide 经完整 handler 链路（Approvals.Decide → OnApprovalDecided
	// 同步执行 → batchApprovalExecution 读回填），与生产路径逐字节一致。
	type executionSummary struct {
		ExitCode  *int   `json:"exit_code"`
		ErrorCode string `json:"error_code"`
		Status    string `json:"status"`
	}
	runDecide := func(t *testing.T, execFn func(context.Context, sshx.Target, sshx.RunRequest) (sshx.RunResult, error)) executionSummary {
		t.Helper()
		r, d, st, ssh := newBatchTestEnv(t)
		addBatchServer(t, st, "web-1", false)
		ssh.execFn = execFn
		// decide 路由也必须在测试身份中间件之下（00012：Service.Decide 要求
		// decided_by 非空；生产路由由 requireAuth 注入）。
		approvalsGroup := r.Group("/api")
		approvalsGroup.Use(withTestAdminIdentity())
		approvalsGroup.POST("/approvals/:id/decide", d.handleDecideApproval)

		// needs_approval 命令（审批减负批起 safe 命令在 standard 档直执行，不再
		// 产生审批）。
		w := postJSON(r, "/api/batch/jobs", createBatchJobRequest{
			Command: "systemctl restart nginx", ServerIDs: []string{"web-1"},
		})
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d: %s", w.Code, w.Body.String())
		}
		var job store.BatchJob
		_ = json.Unmarshal(w.Body.Bytes(), &job)

		// 轮询异步 Dispatch 回填出 awaiting_approval（5s 截止防死循环）。
		var approvalID string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			w = getJSON(r, "/api/batch/jobs/"+job.ID)
			var detail struct {
				Results []store.BatchResult `json:"results"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &detail)
			if len(detail.Results) == 1 && detail.Results[0].ApprovalID != nil {
				approvalID = *detail.Results[0].ApprovalID
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if approvalID == "" {
			t.Fatalf("5s 内未回填 awaiting_approval result")
		}

		w = postJSONAsApprover(r, "/api/approvals/"+approvalID+"/decide", map[string]string{"decision": "approve"})
		if w.Code != http.StatusOK {
			t.Fatalf("decide = %d: %s", w.Code, w.Body.String())
		}
		var res struct {
			Execution executionSummary `json:"execution"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatalf("decide json: %v", err)
		}
		return res.Execution
	}

	t.Run("通道失败 exit_code=-1（键不得缺省）", func(t *testing.T) {
		// 目标 SSH 不可达：Execute 返回连接错误 → 回填 ExitCode=nil。
		exec := runDecide(t, func(context.Context, sshx.Target, sshx.RunRequest) (sshx.RunResult, error) {
			return sshx.RunResult{}, errors.New("connection refused")
		})
		if exec.ExitCode == nil {
			t.Fatalf("execution.exit_code 键缺省（回归：前端显示「退出码 undefined」）: %+v", exec)
		}
		if *exec.ExitCode != -1 {
			t.Fatalf("execution.exit_code = %d, want -1（通道失败口径）", *exec.ExitCode)
		}
		if exec.ErrorCode != "SSH_EXEC_FAILED" {
			t.Fatalf("execution.error_code = %q, want SSH_EXEC_FAILED", exec.ErrorCode)
		}
		if exec.Status != "failed" {
			t.Fatalf("execution.status = %q, want failed", exec.Status)
		}
	})

	t.Run("执行成功 exit_code 透传", func(t *testing.T) {
		exec := runDecide(t, func(context.Context, sshx.Target, sshx.RunRequest) (sshx.RunResult, error) {
			return sshx.RunResult{ExitCode: 3, Combined: "done"}, nil // 非 0 退出码更具区分度
		})
		if exec.ExitCode == nil || *exec.ExitCode != 3 {
			t.Fatalf("execution.exit_code = %v, want 3", exec.ExitCode)
		}
		if exec.ErrorCode != "" {
			t.Fatalf("execution.error_code = %q, want 空", exec.ErrorCode)
		}
		if exec.Status != "executed" {
			t.Fatalf("execution.status = %q, want executed", exec.Status)
		}
	})
}
