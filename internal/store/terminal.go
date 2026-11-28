// W3：终端会话（terminal_sessions）的领域类型、参数与仓储接口。
//
// 契约 3.1/3.2/3.3/3.4 定稿内容。并行开发期独立成文件以避免与 BE1/W1
// 同时编辑 models.go/params.go/interfaces.go 冲突；集成时可归位。
package store

import (
	"context"
	"time"
)

// InteractiveSessionStatus 是交互会话状态（终端/RDP 共用）。
type InteractiveSessionStatus string

const (
	SessionActive InteractiveSessionStatus = "active"
	SessionClosed InteractiveSessionStatus = "closed"
)

// TerminalSession 是堡垒机式终端会话（SSH PTY + asciinema v2 录制）。
type TerminalSession struct {
	ID         string   `json:"id"`
	ServerID   string   `json:"server_id"`
	ServerName string   `json:"server_name"` // JOIN servers.name；删除后空串
	ServerOS   ServerOS `json:"os"`
	// UserID 是会话 owner（00012）；列表/WS 归属校验用，不进入 API 响应。
	UserID string `json:"-"`
	// GrantID 是创建会话所依据的 terminal grant（approvals.id，00015）；
	// 00017 起授权不消费，撤销授权时按它关闭该授权建立的会话，不进入
	// API 响应。
	GrantID        string                   `json:"-"`
	Username       string                   `json:"username"` // 发起者用户名（JOIN users.username）
	Status         InteractiveSessionStatus `json:"status"`
	Cols           int                      `json:"cols"`
	Rows           int                      `json:"rows"`
	EndedReason    string                   `json:"ended_reason"` // ''|client_closed|idle_timeout|max_duration|server_shutdown|error
	RecordingFile  string                   `json:"-"`            // DATA_DIR/recordings/<id>.cast；空=未落盘
	HasRecording   bool                     `json:"has_recording"`
	BytesWritten   int64                    `json:"bytes_written"`
	StartedAt      time.Time                `json:"started_at"`
	LastActivityAt time.Time                `json:"last_activity_at"`
	EndedAt        *time.Time               `json:"ended_at"`
	CreatedAt      time.Time                `json:"created_at"`
	UpdatedAt      time.Time                `json:"updated_at"`
}

// CreateTerminalSessionParams 创建终端会话。
type CreateTerminalSessionParams struct {
	ServerID string
	UserID   string
	// GrantID 是本次创建所依据的 terminal grant（approvals.id）；空串表示
	// 无来源授权（00015 前历史行/单测直接建行）。
	GrantID   string
	Cols      int // 10..500，缺省 120
	Rows      int // 4..200，缺省 40
	StartedAt time.Time
}

// CloseInteractiveSessionParams 关闭交互会话（终端/RDP 共用）。
type CloseInteractiveSessionParams struct {
	ID           string
	Reason       string // client_closed|idle_timeout|max_duration|server_shutdown|error
	EndedAt      time.Time
	BytesWritten int64
}

// InteractiveSessionFilter 交互会话列表过滤。
type InteractiveSessionFilter struct {
	Status   InteractiveSessionStatus // ""=不过滤
	ServerID string                   // ""=不过滤
	// UserID 非空时在 SQL WHERE 内强制 t.user_id 匹配（契约 12.3 第 4 条）：
	// 归属过滤必须发生在 LIMIT 之前，否则他人会话占满 limit 窗口、本人
	// 列表为空（与会话目录 12.3 第 3 条同一理由）。调用方必须显式提供
	// 用户范围；空值仅允许用于治理类查询（audit:read 跨用户只读、管理员
	// 视图、内部治理扫描）——业务 handler 取不到用户身份时必须拒绝
	// 请求，不得让空值落成「不过滤」的失败开放语义。
	UserID string // ""=不过滤（仅治理类查询允许）
	// GrantID 非空时只返回由该 terminal grant 建立的会话（00017：撤销授权
	// 即时断开该授权建立的全部活动会话，按它定位会话行）。空串=不过滤。
	GrantID string // ""=不过滤
	Limit   int    // 1..200
}

// TerminalSessionStore 是终端会话仓储。写方法不得改变已 closed 会话
// （幂等返回现状或 ErrConflict）。
type TerminalSessionStore interface {
	Create(ctx context.Context, p CreateTerminalSessionParams) (TerminalSession, error)
	Get(ctx context.Context, id string) (TerminalSession, error)
	List(ctx context.Context, f InteractiveSessionFilter) ([]TerminalSession, error)
	TouchActivity(ctx context.Context, id string, at time.Time, bytesWritten int64) error
	Close(ctx context.Context, p CloseInteractiveSessionParams) (TerminalSession, error)
	CountActive(ctx context.Context) (int64, error)
	CountActiveByServer(ctx context.Context, serverID string) (int64, error)
}
