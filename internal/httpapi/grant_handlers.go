// 00012/00017：JIT 终端/RDP 授权（契约 12.3 第 12 条 / 12.4 第 4 条）。
//
// 流程：POST /api/term|rdp/grants 创建 source=terminal 审批（grant_kind +
// 30 分钟审批窗口 + 必填 reason）→ 有 approval:decide 的他人经
// POST /api/approvals/:id/decide 批准 → 授权永久可用（00017：不再单次消费，
// 新批准的授权 grant_expires_at=NULL），直到管理员撤销
// （DELETE /api/term|rdp/grants/:id，撤销即时关闭该授权建立的活动会话）
// 或账号收敛（停用/改角色/重置密码）。
// 开会话时服务端按「用户 + 服务器 + grant_kind」查找有效授权，找不到即
// 403 TERMINAL_APPROVAL_REQUIRED（fail-closed）。
package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"aiops/internal/apierr"
	"aiops/internal/approvals"
	"aiops/internal/audit"
	"aiops/internal/authz"
	"aiops/internal/store"
)

// terminalGrantTTL 是 grant 审批窗口（契约 12.5：pending 行 now()+30m 未被
// 批准即作废）。00017 起它与授权有效期无关——批准后的授权永久可用。
const terminalGrantTTL = 30 * time.Minute

// grantReasonMax 是申请理由的长度上限（去掉首尾空白后 1..500 字），
// 随 00017 的必填要求一起落审批记录（approvals.reason）。
const grantReasonMax = 500

type grantCreateRequest struct {
	ServerID string `json:"server_id"`
	// Reason 是申请理由（00017 起必填）：审批者据此判断是否放行，落
	// approvals.reason 并经审批详情接口返回。
	Reason string `json:"reason"`
}

func (d *Deps) handleCreateTermGrant(c *gin.Context) {
	d.createTerminalGrant(c, "term")
}

func (d *Deps) handleCreateRdpGrant(c *gin.Context) {
	d.createTerminalGrant(c, "rdp")
}

// createTerminalGrant 为当前用户与目标服务器创建待批准的 JIT grant。
func (d *Deps) createTerminalGrant(c *gin.Context, kind string) {
	if !d.requireStore(c) {
		return
	}
	var req grantCreateRequest
	if !bindJSONStrict(c, &req) {
		return
	}
	if _, err := uuid.Parse(req.ServerID); err != nil {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "server_id must be a uuid")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	// 与仓库其余文本字段同口径：按 rune 计数（中文 1 字=1）。
	if reason == "" || utf8.RuneCountInString(reason) > grantReasonMax {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed,
			"reason must be 1 to 500 characters")
		return
	}
	server, err := d.Store.Servers().Get(c.Request.Context(), req.ServerID)
	if err != nil {
		d.handleStoreError(c, err, apierr.ServerNotFound)
		return
	}
	user, ok := userFromContext(c)
	if !ok {
		writeError(c, apierr.AuthRequired, "authentication required")
		return
	}
	// 契约 12.3 第 11 条：单管理员降级模式不得申请 JIT 终端/RDP 授权。
	if !d.requireSecondApprover(c, authz.PermTerminal, "terminal.grant") {
		return
	}
	if d.Approvals == nil {
		writeErrorStatus(c, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "approval service unavailable")
		return
	}
	grantKind := kind
	serverID := server.ID
	// 00017：同一用户对同一服务器的同一类型已有有效授权时不接受重复申请
	// （授权永久可用，重复申请只会给审批队列制造噪音）——409 说明已有授权。
	grants := store.GrantStoreOf(d.Store)
	if grants != nil {
		if _, gerr := grants.ConsumeGrant(c.Request.Context(), store.ConsumeGrantParams{
			UserID:    user.ID,
			ServerID:  serverID,
			GrantKind: grantKind,
			Now:       d.Clock().UTC(),
		}); gerr == nil {
			writeAPIError(c, http.StatusConflict, apierr.Conflict,
				"an approved "+kind+" grant for this server is already active")
			return
		}
	}
	// GrantExpiresAt 不再设置（00017：新批准的授权永久可用）；expires 只
	// 是 pending 行的审批窗口，30 分钟内未被批准即作废。
	expires := d.Clock().UTC().Add(terminalGrantTTL)
	ap, err := d.Approvals.Create(c.Request.Context(), approvals.CreateRequest{
		Source:       "terminal",
		ServerID:     &serverID,
		ServerName:   server.Name,
		Command:      "",
		RiskLevel:    "safe",
		Reason:       reason,
		ApprovalMode: string(store.ApprovalModeStandard),
		RequestID:    c.GetString("request_id"),
		RequestedBy:  user.ID,
		GrantKind:    &grantKind,
		ExpiresAt:    expires,
	})
	if err != nil {
		d.logHandlerError(c, "create terminal grant failed", err)
		writeError(c, apierr.Internal, "internal server error")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"approval": ap,
		"grant": gin.H{
			"approval_id": ap.ID,
			"grant_kind":  kind,
			"server_id":   server.ID,
		},
	})
}

// terminalGrantAuditDetail 是 grant 生命周期审计的 detail（契约 9.7 口径）。
// 00017 起授权不被消费，detail 不再有 consumed_at；sessionID 非空表示
// 「本次会话依据此授权」（terminal.grant_consumed 只在会话成功建立后写，
// 避免 429/409 时出现没有对应 session.start 的消费审计）。
func terminalGrantAuditDetail(ap store.Approval, kind, sessionID string) map[string]any {
	detail := map[string]any{
		"approval_id":  ap.ID,
		"grant_kind":   kind,
		"requested_by": ap.RequestedBy,
	}
	if sessionID != "" {
		detail["session_id"] = sessionID
	}
	if ap.ServerID != nil {
		detail["server_id"] = *ap.ServerID
	}
	return detail
}

// lookupTerminalGrant 查找当前用户对目标服务器与类型的一条有效授权
// （00017：approved + 未撤销 + 未过期 + requested_by=本人 + server_id 匹配），
// 找不到已写 403 响应并返回 false。grantID 是旧前端的兼容参数：带上时按
// id 精确查找（归属校验不变），不带时取最新批准的一条；两者都不再「消费」。
//
// terminal.grant_consumed 审计不在这里写：授权查找成功不代表会话建立
// （随后可能 429 全局上限/409 冲突），消费审计由调用方在会话行成功建立
// 之后补写（auditGrantConsumed），保证审计里每条「消费授权」都有对应的
// session.start。
func (d *Deps) lookupTerminalGrant(c *gin.Context, grantID, serverID, kind string) (store.Approval, bool) {
	// grantID 非空时必须是合法 uuid，否则按无授权处理（fail-closed）。
	if grantID != "" {
		if _, err := uuid.Parse(grantID); err != nil {
			writeErrorStatus(c, http.StatusForbidden, "TERMINAL_APPROVAL_REQUIRED",
				"an approved terminal grant is required")
			return store.Approval{}, false
		}
	}
	grants := store.GrantStoreOf(d.Store)
	if grants == nil {
		writeErrorStatus(c, http.StatusServiceUnavailable, apierr.ServiceUnavailable,
			"terminal grant store unavailable")
		return store.Approval{}, false
	}
	user, _ := userFromContext(c)
	ap, err := grants.ConsumeGrant(c.Request.Context(), store.ConsumeGrantParams{
		ApprovalID: grantID,
		UserID:     user.ID,
		ServerID:   serverID,
		GrantKind:  kind,
		Now:        d.Clock().UTC(),
	})
	switch {
	case err == nil:
		return ap, true
	case errors.Is(err, store.ErrGrantKindMismatch):
		writeErrorStatus(c, http.StatusForbidden, "TERMINAL_GRANT_KIND_MISMATCH",
			"grant kind does not match the endpoint")
		return store.Approval{}, false
	case errors.Is(err, store.ErrGrantUnavailable), errors.Is(err, store.ErrNotFound):
		writeErrorStatus(c, http.StatusForbidden, "TERMINAL_APPROVAL_REQUIRED",
			"an approved terminal grant is required")
		return store.Approval{}, false
	default:
		d.logHandlerError(c, "lookup terminal grant failed", err)
		writeError(c, apierr.Internal, "internal server error")
		return store.Approval{}, false
	}
}

// auditGrantConsumed 在会话行成功建立之后写 terminal.grant_consumed 审计
// （动作名保留，语义是「本次会话依据此授权」）：会话行落 grant_id、审计
// detail 带 session_id，审计页可直接回答「谁在哪台服务器上用了哪条授权、
// 何时」（契约 12.3 第 12 条）。
func (d *Deps) auditGrantConsumed(c *gin.Context, ap store.Approval, kind, sessionID string) {
	user, _ := userFromContext(c)
	sid := derefServerID(ap.ServerID)
	d.auditEnqueue(c, audit.Event{
		ActorType:    "user",
		ActorID:      user.ID,
		Action:       "terminal.grant_consumed",
		ResourceType: "approval",
		ResourceID:   ap.ID,
		ServerID:     &sid,
		Detail:       terminalGrantAuditDetail(ap, kind, sessionID),
	})
}

// availableGrantPage 是「可用 JIT 授权」响应（第 2 轮走查 low）：发起人
// 打开终端/桌面前先看到已批准、未撤销、未过期的授权；管理员（user:write）
// 看到全部用户的有效授权（00017）。管理员分支附 total（满足条件的总数）
// 与 next_cursor（翻页游标，空=没有更多页）——授权持续累积，单页 200 条
// 上限必须能翻页治理。
type availableGrantPage struct {
	Items      []store.Approval `json:"items"`
	Count      int              `json:"count"`
	Total      int64            `json:"total"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

func (d *Deps) handleListTermGrants(c *gin.Context) {
	d.listAvailableGrants(c, "term")
}

func (d *Deps) handleListRdpGrants(c *gin.Context) {
	d.listAvailableGrants(c, "rdp")
}

// listAvailableGrants 返回有效授权：普通用户只看到本人授权（他人授权即便
// audit:read 也不可见——授权是个人凭据）；管理员（user:write）返回全部
// 用户的有效授权，供撤销前核对影响面（00017），支持 requested_by 过滤与
// cursor 翻页。
//
// 有界：limit 1..200（缺省 50），store 单页上限同值，不逐条二次查询。
func (d *Deps) listAvailableGrants(c *gin.Context, kind string) {
	if !d.requireStore(c) {
		return
	}
	limit, ok := queryLimit(c)
	if !ok {
		return
	}
	user, ok := userFromContext(c)
	if !ok {
		writeError(c, apierr.AuthRequired, "authentication required")
		return
	}
	adminView := authz.Allowed(c, authz.PermUsersWrite)
	params := store.ListAvailableGrantsParams{
		UserID:    user.ID,
		GrantKind: kind,
		Now:       d.Clock().UTC(),
		Limit:     limit,
	}
	if adminView {
		// 管理员视图：UserID 置空 → ListAllGrants 不按发起人过滤；
		// requested_by 查询参数非空时按发起人过滤（治理视图按人核对）。
		params.UserID = ""
		if raw := c.Query("requested_by"); raw != "" {
			if _, err := uuid.Parse(raw); err != nil {
				writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "requested_by must be a uuid")
				return
			}
			params.RequestedBy = raw
		}
		params.Cursor = c.Query("cursor")
	}
	grants := store.GrantStoreOf(d.Store)
	if grants == nil {
		writeErrorStatus(c, http.StatusServiceUnavailable, apierr.ServiceUnavailable,
			"terminal grant store unavailable")
		return
	}
	// 存储不支持管理员全量列表时按 503 失败关闭：400 会误导调用方以为是
	// 请求参数问题，实际是后端能力缺失。
	if adminView && store.GrantAdminStoreOf(d.Store) == nil {
		writeErrorStatus(c, http.StatusServiceUnavailable, apierr.ServiceUnavailable,
			"terminal grant admin view unavailable")
		return
	}
	if adminView {
		page, err := store.GrantAdminStoreOf(d.Store).ListAllGrants(c.Request.Context(), params)
		if err != nil {
			d.handleStoreError(c, err, apierr.NotFound)
			return
		}
		if page.Items == nil {
			page.Items = []store.Approval{}
		}
		c.JSON(http.StatusOK, availableGrantPage{
			Items: page.Items, Count: len(page.Items),
			Total: page.Total, NextCursor: page.NextCursor,
		})
		return
	}
	items, err := grants.ListAvailableGrants(c.Request.Context(), params)
	if err != nil {
		d.handleStoreError(c, err, apierr.NotFound)
		return
	}
	if items == nil {
		items = []store.Approval{}
	}
	c.JSON(http.StatusOK, availableGrantPage{Items: items, Count: len(items), Total: int64(len(items))})
}

// handleRevokeTermGrant / handleRevokeRdpGrant：管理员撤销一条授权
// （00017，DELETE /api/term|rdp/grants/:id，user:write 由路由守卫强制）。
func (d *Deps) handleRevokeTermGrant(c *gin.Context) {
	d.revokeTerminalGrant(c, "term")
}

func (d *Deps) handleRevokeRdpGrant(c *gin.Context) {
	d.revokeTerminalGrant(c, "rdp")
}

// revokeTerminalGrant 撤销一条 source=terminal 的 approved 授权并把
// terminal.grant_revoked 审计与撤销同一事务提交（契约 12.3 第 19 条：
// 「授权失效了但没有审计」视为缺陷——撤销后授权立即不可用，审计员必须能
// 回答「谁、何时、撤了哪条」）。grant_kind 取自 URL 路径（term|rdp 端点），
// 与授权行的 grant_kind 不匹配按「不存在」处理（404、不写审计——跨类型
// 撤销不得改写他人类型的授权，审计的 grant_kind 一律取授权行上的真实值）。
// 撤销事务提交后立即关闭该授权建立的全部活动终端/RDP 会话（即时生效）。
func (d *Deps) revokeTerminalGrant(c *gin.Context, kind string) {
	if !d.requireStore(c) {
		return
	}
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "id must be a uuid")
		return
	}
	admins := store.GrantAdminStoreOf(d.Store)
	if admins == nil {
		writeErrorStatus(c, http.StatusServiceUnavailable, apierr.ServiceUnavailable,
			"terminal grant store unavailable")
		return
	}
	user, ok := userFromContext(c)
	if !ok {
		writeError(c, apierr.AuthRequired, "authentication required")
		return
	}
	now := d.Clock().UTC()
	var revoked store.Approval
	outboxUsed := false
	revokeAuditDetail := func(row store.Approval) map[string]any {
		return map[string]any{
			"approval_id":  row.ID,
			"grant_kind":   grantKindOf(row.GrantKind),
			"server_id":    derefServerID(row.ServerID),
			"requested_by": row.RequestedBy,
			"revoked_by":   user.ID,
			"revoked_at":   now.UTC().Format(time.RFC3339),
		}
	}
	revoke := func(tx store.Store) error {
		txAdmins := store.GrantAdminStoreOf(tx)
		if txAdmins == nil {
			return store.ErrGrantUnavailable
		}
		row, rerr := txAdmins.RevokeGrant(c.Request.Context(), store.RevokeGrantParams{
			ApprovalID: id,
			GrantKind:  kind,
			RevokedBy:  user.ID,
			Now:        now,
		})
		if rerr != nil {
			return rerr
		}
		revoked = row
		var sid *string
		if row.ServerID != nil {
			value := *row.ServerID
			sid = &value
		}
		used, aerr := d.auditInTxCtx(c, tx, audit.Event{
			ActorType:    "user",
			ActorID:      user.ID,
			Action:       "terminal.grant_revoked",
			ResourceType: "approval",
			ResourceID:   row.ID,
			ServerID:     sid,
			Detail:       revokeAuditDetail(row),
		})
		outboxUsed = used
		return aerr
	}
	var err error
	if store.OutboxOf(d.Store) != nil {
		err = d.Store.WithTx(c.Request.Context(), revoke)
	} else {
		err = revoke(d.Store)
	}
	switch {
	case err == nil:
		if !outboxUsed {
			// 无 outbox 能力的存储（内存 fake/骨架）：回落进程内审计，
			// 与撤销同口径（同 payload），保证单测也能断言审计字段。
			sid := derefServerID(revoked.ServerID)
			d.auditEnqueue(c, audit.Event{
				ActorType:    "user",
				ActorID:      user.ID,
				Action:       "terminal.grant_revoked",
				ResourceType: "approval",
				ResourceID:   revoked.ID,
				ServerID:     &sid,
				Detail:       revokeAuditDetail(revoked),
			})
		}
		// 撤销即时生效：提交后关闭该授权建立的全部活动终端/RDP 会话
		//（含「撤销前已通过授权查找、提交后才建行」的竞态会话——
		// CloseByGrant 以 DB 活动行为准）。
		d.closeSessionsByGrant(c.Request.Context(), revoked.ID)
		c.Status(http.StatusNoContent)
	case errors.Is(err, store.ErrGrantUnavailable), errors.Is(err, store.ErrNotFound):
		// 行不存在、未批准、已撤销或类型不匹配：统一 404（不泄露状态细节）。
		writeAPIError(c, http.StatusNotFound, apierr.NotFound, "grant not found")
	default:
		d.logHandlerError(c, "revoke terminal grant failed", err)
		writeError(c, apierr.Internal, "internal server error")
	}
}

// closeSessionsByGrant 关闭由某条授权建立的全部活动终端/RDP 会话（00017
// 撤销即时生效；termx/rdpx 缺失时跳过——骨架部署本就开不了会话）。
func (d *Deps) closeSessionsByGrant(ctx context.Context, grantID string) {
	if d.Term != nil {
		d.Term.CloseByGrant(ctx, grantID, "grant_revoked")
	}
	if d.RDP != nil {
		d.RDP.CloseByGrant(ctx, grantID, "grant_revoked")
	}
}

// derefServerID 是可空 server_id 的审计用展开（nil → ""）。
func derefServerID(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// grantKindOf 是可空 grant_kind 的审计用展开（nil → ""）。
func grantKindOf(p *string) string {
	return derefServerID(p)
}
