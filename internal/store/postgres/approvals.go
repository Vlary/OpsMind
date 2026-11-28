package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"aiops/internal/store"
)

type approvalStore struct{ q querier }

const approvalColumns = `a.id::text, a.conversation_id::text, a.tool_call_id::text, a.source,
	coalesce(a.server_id::text, ''), coalesce(s.name, ''),
	a.command, a.risk_level, a.rule_id, a.reason, a.status, a.approval_mode,
	a.requested_at, a.expires_at, a.decided_at, coalesce(a.decided_by::text, ''), a.note,
	a.edited_command, a.edited_risk_level, a.edited_rule_id,
	a.requested_by::text, coalesce(rb.username, ''), a.legacy, a.break_glass,
	a.grant_kind, a.grant_expires_at, a.consumed_at, a.policy_from, a.policy_to,
	a.revoked_at, coalesce(a.revoked_by::text, '')`

const approvalJoin = ` LEFT JOIN servers s ON s.id = a.server_id
	LEFT JOIN users rb ON rb.id = a.requested_by`

const approvalFrom = ` FROM approvals a` + approvalJoin

// scanApproval 对 conversation_id/tool_call_id 做 NULL 透明读取（四期 C1，
// 契约 3.4）：列 NULL ↔ Go nil（console 审批）；source 缺省 'chat' 防御
// 00006 之前语义的行。approval_mode 缺省 'standard' 防御 00008 之前的行
// （迁移 DEFAULT 已回填，双保险）。
func scanApproval(row pgx.Row) (store.Approval, error) {
	var a store.Approval
	var serverID, decidedBy, revokedBy string
	var conversationID, toolCallID *string
	err := row.Scan(&a.ID, &conversationID, &toolCallID, &a.Source,
		&serverID, &a.ServerName, &a.Command, &a.RiskLevel, &a.RuleID, &a.Reason, &a.Status, &a.ApprovalMode,
		&a.RequestedAt, &a.ExpiresAt, &a.DecidedAt, &decidedBy, &a.Note,
		&a.EditedCommand, &a.EditedRiskLevel, &a.EditedRuleID,
		&a.RequestedBy, &a.RequestedByName, &a.Legacy, &a.BreakGlass,
		&a.GrantKind, &a.GrantExpiresAt, &a.ConsumedAt, &a.PolicyFrom, &a.PolicyTo,
		&a.RevokedAt, &revokedBy)
	if err != nil {
		return store.Approval{}, mapError(err)
	}
	a.ConversationID = conversationID
	a.ToolCallID = toolCallID
	if a.Source == "" {
		a.Source = "chat"
	}
	if a.ApprovalMode == "" {
		a.ApprovalMode = store.ApprovalModeStandard
	}
	a.ServerID = nullableString(serverID)
	a.DecidedBy = nullableString(decidedBy)
	a.RevokedBy = nullableString(revokedBy)
	a.RequestedAt = utc(a.RequestedAt)
	a.ExpiresAt = utc(a.ExpiresAt)
	if a.DecidedAt != nil {
		decided := utc(*a.DecidedAt)
		a.DecidedAt = &decided
	}
	if a.GrantExpiresAt != nil {
		grantExpires := utc(*a.GrantExpiresAt)
		a.GrantExpiresAt = &grantExpires
	}
	if a.ConsumedAt != nil {
		consumed := utc(*a.ConsumedAt)
		a.ConsumedAt = &consumed
	}
	if a.RevokedAt != nil {
		revoked := utc(*a.RevokedAt)
		a.RevokedAt = &revoked
	}
	return a, nil
}

func (s approvalStore) Create(ctx context.Context, p store.CreateApprovalParams) (store.Approval, error) {
	requestedAt := p.CreatedAt
	if requestedAt.IsZero() {
		requestedAt = time.Now().UTC()
	}
	source := p.Source
	if source == "" {
		source = "chat"
	}
	// 六期 BE-P（契约 3.4）：ApprovalMode 空串按 'standard' 落库。
	approvalMode := p.ApprovalMode
	if approvalMode == "" {
		approvalMode = string(store.ApprovalModeStandard)
	}
	// 00012：requested_by NOT NULL。显式 RequestedBy 优先（chat=会话 owner /
	// console=HTTP 用户）；空串回落到会话 owner，再回落到最早用户（迁移回填语义）。
	return scanApproval(s.q.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO approvals (conversation_id, tool_call_id, source, server_id, command,
				risk_level, rule_id, reason, status, approval_mode, requested_at, expires_at, requested_by,
				grant_kind, grant_expires_at, policy_from, policy_to)
			VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5, $6, $7, $8, 'pending', $9, $10, $11,
				COALESCE($12::uuid,
					(SELECT user_id FROM conversations WHERE id = $1::uuid),
					(SELECT id FROM users ORDER BY created_at ASC, id ASC LIMIT 1)),
				$13, $14, $15, $16)
			RETURNING *
		)
		SELECT `+approvalColumns+` FROM inserted a`+approvalJoin,
		ptrOrNil(p.ConversationID), ptrOrNil(p.ToolCallID), source, ptrOrNil(p.ServerID),
		p.Command, p.RiskLevel, p.RuleID, p.Reason, approvalMode, utc(requestedAt), utc(p.ExpiresAt),
		ptrOrNil(optionalID(p.RequestedBy)),
		ptrOrNil(p.GrantKind), utcPtr(p.GrantExpiresAt), ptrOrNil(p.PolicyFrom), ptrOrNil(p.PolicyTo)))
}

func (s approvalStore) Get(ctx context.Context, id string) (store.Approval, error) {
	return scanApproval(s.q.QueryRow(ctx,
		`SELECT `+approvalColumns+approvalFrom+` WHERE a.id = $1::uuid`, id))
}

func (s approvalStore) List(ctx context.Context, conversationID string, status store.ApprovalStatus, limit int) ([]store.Approval, error) {
	n, err := pageLimit(limit)
	if err != nil {
		return nil, err
	}
	// 条件按需拼接：`a.conversation_id::text = $1` 会让
	// approvals_conversation_requested_idx 失效。
	where := []string{"TRUE"}
	args := make([]any, 0, 3)
	if conversationID != "" {
		args = append(args, conversationID)
		where = append(where, fmt.Sprintf("a.conversation_id = $%d::uuid", len(args)))
	}
	if status != "" {
		args = append(args, string(status))
		where = append(where, fmt.Sprintf("a.status = $%d", len(args)))
	}
	args = append(args, n)
	query := `SELECT ` + approvalColumns + approvalFrom + `
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY a.requested_at DESC, a.id DESC
		LIMIT $` + strconv.Itoa(len(args))
	rows, err := s.q.Query(ctx, query, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()

	items := make([]store.Approval, 0, n)
	for rows.Next() {
		item, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, mapError(rows.Err())
}

// decideSoDClause 是 Decide 的职责分离 SQL 条件（契约 12.3 第 6 条）。
// 独立成常量便于守卫测试断言：应用层先读后写不是唯一防线。
const decideSoDClause = `AND (legacy OR $3::uuid IS NULL OR requested_by <> $3::uuid)`

// decideExpiryClause 是 Decide 的 TTL SQL 兜底（第 11 轮走查 high）：
// approve/deny 只能在 expires_at 晚于决策时刻（$5=decided_at）时落库，
// 与 Service.Decide 的 now >= ExpiresAt 判定同源；expired（Cancel/重启
// 收敛）是系统迁移，不受 TTL 限制。应用层先读后写不是唯一防线：读到时
// 未过期、写入时已过期的竞态也由本条件拒绝。
const decideExpiryClause = `AND (expires_at > $5 OR $2 = 'expired')`

func (s approvalStore) Decide(ctx context.Context, p store.DecideApprovalParams) (store.Approval, error) {
	// 六期 BE-P（契约 3.3/3.4）：同一 UPDATE 落库决策状态与 edited_*
	//（未改写为空串——幂等覆盖）。
	approval, err := scanApproval(s.q.QueryRow(ctx, `
		WITH updated AS (
			UPDATE approvals
			SET status = $2, decided_by = $3::uuid, note = $4, decided_at = $5,
				edited_command = $6, edited_risk_level = $7, edited_rule_id = $8
			WHERE id = $1::uuid AND status = 'pending'
				-- 契约 12.3 第 6 条：职责分离在 DB 层再兜一次（应用层先读后写
				-- 不是唯一防线）。legacy 历史行豁免；decided_by 为空（Cancel/
				-- 过期）不参与比较。
				`+decideSoDClause+`
				`+decideExpiryClause+`
			RETURNING *
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		p.ID, p.Status, nullStr(p.DecidedBy), p.Note, utc(p.DecidedAt),
		p.EditedCommand, p.EditedRiskLevel, p.EditedRuleID))
	if err == nil {
		return approval, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Approval{}, err
	}
	// 0 行：区分不存在与已决策。
	var current store.ApprovalStatus
	checkErr := s.q.QueryRow(ctx, `SELECT status FROM approvals WHERE id = $1::uuid`, p.ID).Scan(&current)
	if checkErr != nil {
		if errors.Is(checkErr, pgx.ErrNoRows) {
			return store.Approval{}, store.ErrNotFound
		}
		return store.Approval{}, mapError(checkErr)
	}
	return store.Approval{}, store.ErrConflict
}

func (s approvalStore) Expire(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.q.Exec(ctx, `
		UPDATE approvals SET status = 'expired'
		WHERE status = 'pending' AND expires_at <= $1`, utc(now))
	return tag.RowsAffected(), mapError(err)
}

// ListExpiredPending 按 expires_at ASC、id ASC 返回一页到期 pending 行
// （ApprovalExpiryScanStore，走查 medium）：过期扫描的逐条审计明细必须
// 覆盖全部到期行——List 的「最新一页 pending 再筛到期」在 pending 积压
// 超过一页时会把已到期的老行漏在页外（有效期放宽后积压更常见），逐条
// 过期审计永久丢失。keyset 游标翻页（expires_at, id 全序），多取一行
// 判断是否还有下一页；游标编解码直接复用 encodeGrantCursor/
// decodeGrantCursor（同为「RFC3339Nano 时间戳|uuid」格式，语义无差别）。
func (s approvalStore) ListExpiredPending(ctx context.Context, now time.Time, cursor string, limit int) ([]store.Approval, string, error) {
	n, err := pageLimit(limit)
	if err != nil {
		return nil, "", err
	}
	where := `a.status = 'pending' AND a.expires_at <= $1`
	args := []any{utc(now)}
	if cursor != "" {
		expiresAt, id, err := decodeGrantCursor(cursor)
		if err != nil {
			return nil, "", store.ErrInvalid
		}
		args = append(args, utc(expiresAt), id)
		where += fmt.Sprintf(` AND (a.expires_at, a.id) > ($%d, $%d::uuid)`, len(args)-1, len(args))
	}
	pageArgs := append(append([]any{}, args...), n+1)
	rows, err := s.q.Query(ctx, `SELECT `+approvalColumns+approvalFrom+`
		WHERE `+where+`
		ORDER BY a.expires_at ASC, a.id ASC
		LIMIT $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		return nil, "", mapError(err)
	}
	items, err := scanApprovalRows(rows, n+1)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > n {
		items = items[:n]
		last := items[len(items)-1]
		next = encodeGrantCursor(last.ExpiresAt, last.ID)
	}
	return items, next, nil
}

// grantValidClause 是「当前用户对该服务器该类型存在有效授权」的 SQL 条件
// （00017：批准后永久可用直到撤销）。有效 = approved + 未撤销 +
// （grant_expires_at 为 NULL 或未到期）+ 非已消费的历史行——00017 前
// 30 分钟内已消费完的旧授权（consumed_at 非空）在升级后不得复活。占位符：
// $1=now、$2=requested_by、$3=server_id、$4=grant_kind。
const grantValidClause = `a.status = 'approved' AND a.source = 'terminal'
		AND a.revoked_at IS NULL
		AND a.consumed_at IS NULL
		AND (a.grant_expires_at IS NULL OR a.grant_expires_at > $1)
		AND a.requested_by = $2::uuid
		AND a.server_id = $3::uuid
		AND a.grant_kind = $4`

// ConsumeGrant 查找当前用户对该服务器该类型的一条有效授权（00017 起）：
// approved + 未撤销 + 未过期 + requested_by=用户 + server_id 匹配 +
// grant_kind 匹配。授权不再被消费（批准一次永久可用，失效只有管理员撤销
// 与账号收敛两条路），因此这里只 SELECT、不再写 consumed_at、不再拒绝
// 第二次使用；方法名保留是为兼容 GrantStore 接口（rbac_grants.go）。
//
// ApprovalID 非空时（兼容旧前端传 grant_id）按 id 精确查找——仍校验
// requested_by/server_id 归属，别人的授权不可用（fail-closed）。
func (s approvalStore) ConsumeGrant(ctx context.Context, p store.ConsumeGrantParams) (store.Approval, error) {
	if p.ApprovalID == "" {
		ap, err := scanApproval(s.q.QueryRow(ctx, `
			SELECT `+approvalColumns+approvalFrom+`
			WHERE `+grantValidClause+`
			ORDER BY a.decided_at DESC NULLS LAST, a.id DESC
			LIMIT 1`,
			utc(p.Now), p.UserID, p.ServerID, p.GrantKind))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return store.Approval{}, store.ErrGrantUnavailable
			}
			return store.Approval{}, err
		}
		return ap, nil
	}
	ap, err := scanApproval(s.q.QueryRow(ctx, `
		SELECT `+approvalColumns+approvalFrom+`
		WHERE a.id = $5::uuid AND `+grantValidClause,
		utc(p.Now), p.UserID, p.ServerID, p.GrantKind, p.ApprovalID))
	if err == nil {
		return ap, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Approval{}, err
	}
	// 0 行：区分「类型用错」与「没有可用 grant」（不泄露更细原因）。
	var kind string
	checkErr := s.q.QueryRow(ctx, `
		SELECT coalesce(grant_kind, '') FROM approvals
		WHERE id = $1::uuid AND source = 'terminal'`, p.ApprovalID).Scan(&kind)
	if checkErr != nil {
		if errors.Is(checkErr, pgx.ErrNoRows) {
			return store.Approval{}, store.ErrGrantUnavailable
		}
		return store.Approval{}, mapError(checkErr)
	}
	if kind != p.GrantKind {
		return store.Approval{}, store.ErrGrantKindMismatch
	}
	return store.Approval{}, store.ErrGrantUnavailable
}

// RevokeGrant 管理员撤销一条终端/RDP 授权（00017）：只在 approved 且未撤销
// 的 source=terminal 行上生效，且 grant_kind 必须与端点匹配（跨类型撤销按
// 「不存在」处理，0 行不写审计——走查实测此前能跨类型撤销并把审计的
// grant_kind 记成 URL 路径），写 revoked_at/revoked_by；status 保持 approved
// （审批事实），「有效授权」查询一律带 revoked_at IS NULL。pending/expired
// 行无撤销意义；重复撤销同样 0 行——统一返回 ErrGrantUnavailable（接口
// 契约与 fake 语义，httpapi 映射 404）。
func (s approvalStore) RevokeGrant(ctx context.Context, p store.RevokeGrantParams) (store.Approval, error) {
	ap, err := scanApproval(s.q.QueryRow(ctx, `
		WITH updated AS (
			UPDATE approvals
			SET revoked_at = $2, revoked_by = $3::uuid
			WHERE id = $1::uuid AND source = 'terminal'
				AND grant_kind = $4
				AND status = 'approved' AND revoked_at IS NULL
			RETURNING *
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		p.ApprovalID, utc(p.Now), nullStr(p.RevokedBy), p.GrantKind))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Approval{}, store.ErrGrantUnavailable
		}
		return store.Approval{}, err
	}
	return ap, nil
}

// grantListPageSize 是授权列表单页上限（与 pageLimit 同界，1..200）。
//
// ListAllGrants 的排序与游标：授权会持续累积且永久授权不再过期，旧的
// 「按 grant_expires_at 升序」排序会把最需要治理的最新授权挤出 200 条
// 窗口，因此改为 requested_at DESC、id DESC（最新申请在前），游标
// （requested_at, id）元组随页携带，保证翻页稳定。

// ListAllGrants 返回全部用户的有效授权（管理员视图，00017）。UserID 为空
// 表示不按发起人过滤（RequestedBy 非空时按发起人过滤——治理视图按人核对
// 影响面）；非空时退化为 ListAvailableGrants 同语义。返回满足条件的总数
// 与 next_cursor 游标（空串=没有更多页），单页 limit 1..200。
func (s approvalStore) ListAllGrants(ctx context.Context, p store.ListAvailableGrantsParams) (store.GrantListPage, error) {
	if p.UserID != "" {
		items, err := s.ListAvailableGrants(ctx, p)
		if err != nil {
			return store.GrantListPage{}, err
		}
		return store.GrantListPage{Items: items, Total: int64(len(items))}, nil
	}
	if p.GrantKind != "" && p.GrantKind != "term" && p.GrantKind != "rdp" {
		return store.GrantListPage{}, store.ErrInvalid
	}
	n, err := pageLimit(p.Limit)
	if err != nil {
		return store.GrantListPage{}, err
	}
	where := `a.source = 'terminal' AND a.status = 'approved'
		AND a.revoked_at IS NULL
		AND a.consumed_at IS NULL
		AND (a.grant_expires_at IS NULL OR a.grant_expires_at > $1)`
	args := []any{utc(p.Now)}
	if p.GrantKind != "" {
		args = append(args, p.GrantKind)
		where += ` AND a.grant_kind = $` + strconv.Itoa(len(args))
	}
	if p.RequestedBy != "" {
		args = append(args, p.RequestedBy)
		where += ` AND a.requested_by = $` + strconv.Itoa(len(args)) + `::uuid`
	}
	// 满足条件的总数（与分页无关，前端展示「共 N 条」）。count 不带游标
	// 条件——pgx 会把全部参数发给 server，多余的绑定参数会被拒绝。
	var total int64
	if err := s.q.QueryRow(ctx, `SELECT count(*)`+approvalFrom+` WHERE `+where, args...).Scan(&total); err != nil {
		return store.GrantListPage{}, mapError(err)
	}
	// 多取一行判断是否还有下一页；游标（requested_at, id）元组取自本页
	// 最后一行，翻页稳定（requested_at DESC、id DESC 全序）。
	whereExpr := where
	if p.Cursor != "" {
		requestedAt, id, err := decodeGrantCursor(p.Cursor)
		if err != nil {
			return store.GrantListPage{}, store.ErrInvalid
		}
		args = append(args, utc(requestedAt), id)
		whereExpr += fmt.Sprintf(`
		AND (a.requested_at, a.id) < ($%d, $%d::uuid)`, len(args)-1, len(args))
	}
	pageArgs := append(append([]any{}, args...), n+1)
	rows, err := s.q.Query(ctx, `SELECT `+approvalColumns+approvalFrom+`
		WHERE `+whereExpr+`
		ORDER BY a.requested_at DESC, a.id DESC
		LIMIT $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		return store.GrantListPage{}, mapError(err)
	}
	defer rows.Close()

	items := make([]store.Approval, 0, n)
	for rows.Next() {
		item, err := scanApproval(rows)
		if err != nil {
			return store.GrantListPage{}, err
		}
		items = append(items, item)
	}
	if err := mapError(rows.Err()); err != nil {
		return store.GrantListPage{}, err
	}
	next := ""
	if len(items) > n {
		items = items[:n]
		last := items[len(items)-1]
		next = encodeGrantCursor(last.RequestedAt, last.ID)
	}
	return store.GrantListPage{Items: items, Total: total, NextCursor: next}, nil
}

// encodeGrantCursor 把翻页游标编码为 "requested_at|id"（requested_at 用
// RFC3339Nano 保精度；id 是 approvals.id 的 uuid 文本）。
func encodeGrantCursor(requestedAt time.Time, id string) string {
	return requestedAt.UTC().Format(time.RFC3339Nano) + "|" + id
}

// decodeGrantCursor 解析 encodeGrantCursor 的游标；格式非法返回错误
// （httpapi 映射 400）。
func decodeGrantCursor(cursor string) (time.Time, string, error) {
	idx := strings.LastIndexByte(cursor, '|')
	if idx <= 0 || idx == len(cursor)-1 {
		return time.Time{}, "", fmt.Errorf("invalid grant cursor %q", cursor)
	}
	at, err := time.Parse(time.RFC3339Nano, cursor[:idx])
	if err != nil {
		return time.Time{}, "", fmt.Errorf("invalid grant cursor timestamp: %w", err)
	}
	return at, cursor[idx+1:], nil
}

// revokeReturnLimit 是收敛类 UPDATE 的单轮修改与返回上限（防 OOM 铁律，
// 与 store.RevokeBatchSize 同值）。行数限制必须放进修改数据的 candidate
// CTE——LIMIT 放在外层会让 UPDATE 改掉全部匹配行却只返回一部分，超出
// 的行从此不再匹配 WHERE、永远漏写审计（契约 12.3 第 19 条）；调用方在
// 同一事务内按批循环直到收敛完毕。
const revokeReturnLimit = store.RevokeBatchSize

// scanApprovalRows 把多行审批结果读成切片（上限 limit，防无界读取）。
func scanApprovalRows(rows pgx.Rows, limit int) ([]store.Approval, error) {
	defer rows.Close()
	out := make([]store.Approval, 0, limit)
	for rows.Next() {
		item, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
		if len(out) >= limit {
			break
		}
	}
	return out, mapError(rows.Err())
}

// ExpirePendingGrantsByUser 收敛该用户的 pending terminal grant（00017 起
// 授权不被消费，pending 行天然「未消费」）：
// 停用/改角色/吊销售后授权不得继续可用（契约 12.3 第 12 条）。
//
// candidate CTE 先 LIMIT 再 UPDATE：单轮至多修改 revokeReturnLimit 行，
// 且「改掉的行」与返回行严格一致。返回受影响的行：调用方在同一事务内
// 逐条写 terminal.grant_expired 审计并按批循环（走查第 3 轮 high：此前
// 只 UPDATE、无审计，审计员无法证明授权是被系统作废还是丢失）。
//
// FOR UPDATE 不带 SKIP LOCKED：这是账号收敛路径，调用方以「返回不足一批」
// 判定收敛完毕；若跳过正被并发决策（批准/拒绝）锁住的行，该行本轮不修改
// 也不返回，随后仍可能被批准成永久授权，收敛意图落空。这里必须等待锁
// 释放（批准者事务很短），不能与后台过期扫描（ExpireStaleGrants）同语义。
func (s approvalStore) ExpirePendingGrantsByUser(ctx context.Context, userID string, now time.Time) ([]store.Approval, error) {
	rows, err := s.q.Query(ctx, `
		WITH candidate AS (
			SELECT id FROM approvals
			WHERE source = 'terminal' AND status = 'pending' AND requested_by = $1::uuid
			ORDER BY id
			LIMIT `+strconv.Itoa(revokeReturnLimit)+`
			FOR UPDATE
		), updated AS (
			UPDATE approvals a
			SET status = 'expired', note = 'rbac:user_revoked', decided_at = $2
			FROM candidate c
			WHERE a.id = c.id
			RETURNING a.*
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		userID, utc(now))
	if err != nil {
		return nil, mapError(err)
	}
	return scanApprovalRows(rows, revokeReturnLimit)
}

// ListAvailableGrants 返回该用户的有效 terminal grant（契约 12.5：发起人
// 打开终端/桌面前可先看到自己有哪些授权可用）。00017 起有效 = approved +
// 未撤销 +（grant_expires_at 为 NULL=永久 或未到期）+ 非已消费的历史行
// （consumed_at 只存在于 00017 前已用完的旧授权，升级后不得再展示/可用）。
//
// 有界读取：limit 1..200（缺省 50），按 grant_expires_at ASC（最先过期的
// 排前面，永久授权 NULL 排后）。只按 requested_by 过滤——授权是个人凭据，
// audit:read 也不得枚举他人 grant（管理员全量视图走 ListAllGrants）。
func (s approvalStore) ListAvailableGrants(ctx context.Context, p store.ListAvailableGrantsParams) ([]store.Approval, error) {
	if p.UserID == "" {
		return nil, store.ErrInvalid
	}
	n, err := pageLimit(p.Limit)
	if err != nil {
		return nil, err
	}
	where := `a.source = 'terminal' AND a.status = 'approved'
		AND a.revoked_at IS NULL
		AND a.consumed_at IS NULL
		AND (a.grant_expires_at IS NULL OR a.grant_expires_at > $1)
		AND a.requested_by = $2::uuid`
	args := []any{utc(p.Now), p.UserID}
	if p.GrantKind != "" {
		if p.GrantKind != "term" && p.GrantKind != "rdp" {
			return nil, store.ErrInvalid
		}
		args = append(args, p.GrantKind)
		where += ` AND a.grant_kind = $` + strconv.Itoa(len(args))
	}
	args = append(args, n)
	rows, err := s.q.Query(ctx, `SELECT `+approvalColumns+approvalFrom+`
		WHERE `+where+`
		ORDER BY a.grant_expires_at ASC, a.id DESC
		LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()

	items := make([]store.Approval, 0, n)
	for rows.Next() {
		item, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, mapError(rows.Err())
}

// ExpirePendingByUser 把该用户一批 pending 审批置 expired，并把由这些审批
// 驱动的 awaiting_approval tool_call 收敛为 expired/APPROVAL_CANCELLED
// （契约 12.3 第 15/22 条：停用/降级/吊销会话必须取消待处理审批，不能留下
// re-enable 后仍可批准的旧审批）。
//
// candidate CTE 先 LIMIT 再 UPDATE：单轮至多修改 revokeReturnLimit 行，
// 且「改掉的行」与返回行严格一致——LIMIT 放在外层会让 UPDATE 改掉全部
// 匹配行却只返回一部分，超出的行下一轮已不是 pending、永远漏写审计
// （契约 12.3 第 19 条）。两条 UPDATE 在调用方事务内执行，业务行与状态
// 收敛同提交。返回本轮受影响的审批行，调用方在同一事务内逐条写
// approval.expired 审计并按批循环（走查第 3 轮 high）。
//
// FOR UPDATE 不带 SKIP LOCKED（同 ExpirePendingGrantsByUser）：账号收敛
// 以「返回不足一批」判定完成，跳过被并发决策锁住的行会让该行漏收敛、
// 之后仍可被批准。等待锁释放（批准者事务很短）才是这里的正确语义。
func (s approvalStore) ExpirePendingByUser(ctx context.Context, userID, note string, now time.Time) ([]store.Approval, error) {
	rows, err := s.q.Query(ctx, `
		WITH candidate AS (
			SELECT id FROM approvals
			WHERE status = 'pending' AND requested_by = $1::uuid
			ORDER BY id
			LIMIT `+strconv.Itoa(revokeReturnLimit)+`
			FOR UPDATE
		), updated AS (
			UPDATE approvals a
			SET status = 'expired', note = $2, decided_at = $3
			FROM candidate c
			WHERE a.id = c.id
			RETURNING a.*
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		userID, note, utc(now))
	if err != nil {
		return nil, mapError(err)
	}
	expiredRows, err := scanApprovalRows(rows, revokeReturnLimit)
	if err != nil {
		return nil, err
	}
	// tool_calls 没有 requested_by 列：经 approvals.tool_call_id 反查。
	// 只匹配本次事务刚收敛的行（decided_at = $3），避免把同一用户历史上
	// 其它原因过期的审批关联的活跃 tool_call 误伤。调用方多轮循环时
	// note/decided_at 相同，条件幂等（已收敛的 tool_call 不再是
	// awaiting_approval），重复执行无害。
	if _, err := s.q.Exec(ctx, `
		UPDATE tool_calls t
		SET status = 'expired', error_code = 'APPROVAL_CANCELLED',
		    error_message = 'approval cancelled: requester account revoked'
		FROM approvals a
		WHERE a.tool_call_id = t.id
		  AND a.requested_by = $1::uuid
		  AND a.status = 'expired'
		  AND a.note = $2
		  AND a.decided_at = $3
		  AND t.status = 'awaiting_approval'`,
		userID, note, utc(now)); err != nil {
		return nil, mapError(err)
	}
	return expiredRows, nil
}

// ExpireStaleGrants 把「已批准、grant_expires_at 非空且已过」的 terminal
// grant 收敛为 expired（走查第 3 轮 medium）：此前只有前端按 grant_expires_at
// 临时推算「已过期」，库里的状态仍是 approved，审计页「终端授权过期」恒空。
//
// 00017 起新批准的授权 grant_expires_at 为 NULL（永久），天然不在候选集；
// 已撤销的行（revoked_at 非空）也排除——撤销是终态，不能再被 sweeper
// 改写成 expired 使审计语义混乱。consumed_at 非空的行同样排除：那是
// 00017 前早已消费完的历史行，升级时保持原样、不再被扫描改写（否则
// 上线后整批历史行被改写并刷出 terminal.grant_expired 审计洪峰）。
//
// 返回受影响的行（有界 limit），调用方在同一事务内逐条写
// terminal.grant_expired 审计。
func (s approvalStore) ExpireStaleGrants(ctx context.Context, now time.Time, limit int) ([]store.Approval, error) {
	if limit <= 0 || limit > revokeReturnLimit {
		limit = revokeReturnLimit
	}
	rows, err := s.q.Query(ctx, `
		WITH candidate AS (
			SELECT id FROM approvals
			WHERE source = 'terminal' AND status = 'approved'
			  AND revoked_at IS NULL
			  AND consumed_at IS NULL
			  AND grant_expires_at IS NOT NULL
			  AND grant_expires_at <= $1
			ORDER BY grant_expires_at ASC, id ASC
			LIMIT `+strconv.Itoa(limit)+`
			FOR UPDATE SKIP LOCKED
		), updated AS (
			UPDATE approvals a
			SET status = 'expired', note = 'grant_expired', decided_at = $1
			FROM candidate c
			WHERE a.id = c.id
			RETURNING a.*
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		utc(now))
	if err != nil {
		return nil, mapError(err)
	}
	return scanApprovalRows(rows, limit)
}

// ExpireApprovedGrantsByUser 把该用户一批已批准且未撤销的 terminal grant
// 置 expired：账号重新启用后不得凭旧审批开会话（评审 high 的 re-enable
// 路径）。00017 起授权不再有「未消费」概念——永久授权同样必须被收敛，
// 条件只剩 revoked_at IS NULL（已撤销行保持撤销终态）；consumed_at 非空的
// 行排除——00017 前已消费完的历史行升级时保持原样，不被收敛改写。
// decided_at 保留原批准时刻（审批事实），note 记录吊销原因。
//
// candidate CTE 先 LIMIT 再 UPDATE：单轮至多修改 revokeReturnLimit 行，
// 且「改掉的行」与返回行严格一致。返回本轮受影响的行，调用方在同一事务
// 内逐条写 terminal.grant_expired 审计并按批循环（走查第 3 轮 high）。
//
// FOR UPDATE 不带 SKIP LOCKED（同 ExpirePendingByUser）：账号收敛以
// 「返回不足一批」判定完成，跳过被并发操作（撤销、消费）锁住的行会让
// 该行漏收敛、账号重启用后旧批准仍可开会话。等待锁释放才是这里的语义。
func (s approvalStore) ExpireApprovedGrantsByUser(ctx context.Context, userID, note string, now time.Time) ([]store.Approval, error) {
	rows, err := s.q.Query(ctx, `
		WITH candidate AS (
			SELECT id FROM approvals
			WHERE source = 'terminal' AND status = 'approved' AND revoked_at IS NULL
			  AND consumed_at IS NULL
			  AND requested_by = $1::uuid
			ORDER BY id
			LIMIT `+strconv.Itoa(revokeReturnLimit)+`
			FOR UPDATE
		), updated AS (
			UPDATE approvals a
			SET status = 'expired', note = $2
			FROM candidate c
			WHERE a.id = c.id
			RETURNING a.*
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		userID, note)
	if err != nil {
		return nil, mapError(err)
	}
	return scanApprovalRows(rows, revokeReturnLimit)
}

// ApproveBreakGlass 主机侧单次批准（契约 12.3 第 11 条）：只动 pending 行，
// 置 approved + break_glass=true，decided_by 保持 NULL（没有 HTTP 用户），
// note 记录 --reason。0 行时区分不存在与已决策。
//
// source='chat' 是 DB 层纵深防御：break-glass 的语义只对 chat 命令审批
// 成立（应用层 internal/offline 已按来源拒绝，SQL 再兜一次——日后新增
// 调用方绕过应用层校验时，也不会把 terminal/console 等 pending 行批准成
// break-glass）。被该条件挡住同样走 0 行回查，返回与「已决策」一致的
// ErrConflict。
func (s approvalStore) ApproveBreakGlass(ctx context.Context, approvalID, note string, at time.Time) (store.Approval, error) {
	ap, err := scanApproval(s.q.QueryRow(ctx, `
		WITH updated AS (
			UPDATE approvals
			SET status = 'approved', decided_by = NULL, note = $2,
			    decided_at = $3, break_glass = true
			WHERE id = $1::uuid AND status = 'pending' AND source = 'chat'
			RETURNING *
		)
		SELECT `+approvalColumns+` FROM updated a`+approvalJoin,
		approvalID, note, utc(at)))
	if err == nil {
		return ap, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Approval{}, err
	}
	var current store.ApprovalStatus
	checkErr := s.q.QueryRow(ctx, `SELECT status FROM approvals WHERE id = $1::uuid`, approvalID).Scan(&current)
	if checkErr != nil {
		if errors.Is(checkErr, pgx.ErrNoRows) {
			return store.Approval{}, store.ErrNotFound
		}
		return store.Approval{}, mapError(checkErr)
	}
	return store.Approval{}, store.ErrConflict
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
