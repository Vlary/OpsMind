package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"aiops/internal/store"
)

type sessionStore struct{ q querier }

const sessionColumns = `id::text, user_id::text, token_hash, expires_at, last_seen_at, ip, user_agent, created_at`

func scanSession(row pgx.Row) (store.Session, error) {
	var s store.Session
	err := row.Scan(&s.ID, &s.UserID, &s.TokenHash, &s.ExpiresAt, &s.LastSeenAt, &s.IP, &s.UserAgent, &s.CreatedAt)
	s.ExpiresAt = utc(s.ExpiresAt)
	s.LastSeenAt = utc(s.LastSeenAt)
	s.CreatedAt = utc(s.CreatedAt)
	return s, mapError(err)
}

func (s sessionStore) Create(ctx context.Context, p store.CreateSessionParams) (store.Session, error) {
	createdAt := p.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	return scanSession(s.q.QueryRow(ctx, `
		INSERT INTO sessions (user_id, token_hash, expires_at, last_seen_at, ip, user_agent, created_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)
		RETURNING `+sessionColumns,
		p.UserID, p.TokenHash, utc(p.ExpiresAt), utc(createdAt), p.IP, p.UserAgent, utc(createdAt)))
}

func (s sessionStore) ByTokenHash(ctx context.Context, tokenHash []byte) (store.Session, error) {
	return scanSession(s.q.QueryRow(ctx, `
		SELECT `+sessionColumns+` FROM sessions WHERE token_hash = $1`, tokenHash))
}

// Get 按会话 id 读取（WS 周期复检与 CloseByAuthSession 注册表，
// 契约 12.3 第 13 条）。不存在返回 ErrNotFound。
func (s sessionStore) Get(ctx context.Context, id string) (store.Session, error) {
	return scanSession(s.q.QueryRow(ctx, `
		SELECT `+sessionColumns+` FROM sessions WHERE id = $1::uuid`, id))
}

func (s sessionStore) Touch(ctx context.Context, id string, at time.Time) error {
	tag, err := s.q.Exec(ctx, `UPDATE sessions SET last_seen_at = $2 WHERE id = $1::uuid`, id, utc(at))
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s sessionStore) Delete(ctx context.Context, id string) error {
	return deleteByID(ctx, s.q, "sessions", id)
}

func (s sessionStore) DeleteByUser(ctx context.Context, userID string) error {
	_, err := s.q.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1::uuid`, userID)
	return mapError(err)
}

func (s sessionStore) DeleteExpired(ctx context.Context, before time.Time) (int64, error) {
	tag, err := s.q.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, utc(before))
	return tag.RowsAffected(), mapError(err)
}

// RevokeAllSessions 删除全部登录会话并返回行数。主机侧
// `aiops sessions revoke-all`（数据库从备份恢复后吊销存量会话的收敛手段）
// 经窄接口断言调用；不进 SessionStore 核心接口，避免所有测试 fake 跟着
// 扩方法。必须在调用方事务内执行，与审计同提交。
func (s sessionStore) RevokeAllSessions(ctx context.Context) (int64, error) {
	tag, err := s.q.Exec(ctx, `DELETE FROM sessions`)
	return tag.RowsAffected(), mapError(err)
}
