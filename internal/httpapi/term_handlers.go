// W3：终端会话与录制的 HTTP/WS handler（CONTRACT.md 2.5/6.4）。
//
// WS 升级前校验顺序（写死）：Origin 精确匹配（403）→ opsmind_session
// Cookie 鉴权（401）→ 会话存在且 active 且属于当前用户（404/409）→
// 子协议 opsmind-term-v1（400）→ 升级 101。失败响应是普通 JSON 错误体。
package httpapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"aiops/internal/apierr"
	"aiops/internal/auth"
	"aiops/internal/authz"
	"aiops/internal/store"
	"aiops/internal/termx"
)

// termWSSubprotocol 是终端 WS 的唯一子协议（契约 6.4）。
const termWSSubprotocol = "opsmind-term-v1"

// WS 心跳参数（契约 6.4）：30s ping、90s 无 pong 视为断开。
const (
	wsPingInterval   = 30 * time.Second
	wsPongTimeout    = 90 * time.Second
	wsReadBufferSize = 4096
)

// asciicastContentType 是 .cast 下发的 Content-Type（api/openapi.yaml）。
const asciicastContentType = "application/x-asciicast"

// RegisterTermRoutes 注册 W3 负责的端点。
//
// REST 端点挂 protected（requireAuth）；WS 端点挂裸 api 组——升级前的
// Origin→Cookie→业务→子协议校验由 handler 自行完成（契约 6.4 写死顺序，
// 不复用 GET 不覆盖的 originCheck，也不让 requireAuth 抢在 Origin 之前）。
func (d *Deps) RegisterTermRoutes(protected, api *gin.RouterGroup) {
	// 00012：JIT grant 申请（source=terminal，他人批准后永久可用，00017）。
	d.guard(protected, http.MethodPost, "/term/grants", authz.PermTerminal, d.handleCreateTermGrant)
	// 第 2 轮走查（low）：发起人可见的有效授权列表（只返回本人）。
	d.guard(protected, http.MethodGet, "/term/grants", authz.PermTerminal, d.handleListTermGrants)
	// 00017：管理员撤销一条授权（user:write），写 terminal.grant_revoked。
	d.guard(protected, http.MethodDelete, "/term/grants/:id", authz.PermUsersWrite, d.handleRevokeTermGrant)
	d.guard(protected, http.MethodPost, "/term/sessions", authz.PermTerminal, d.handleCreateTermSession)
	// 列表/录制对 auditor 跨用户只读（audit:read），owner 只看自己。
	d.guardAny(protected, http.MethodGet, "/term/sessions", []authz.Permission{authz.PermTerminal, authz.PermAudit}, d.handleListTermSessions)
	d.guardAny(protected, http.MethodGet, "/term/recordings", []authz.Permission{authz.PermTerminal, authz.PermAudit}, d.handleListTermRecordings)
	d.guardAny(protected, http.MethodGet, "/term/recordings/:id", []authz.Permission{authz.PermTerminal, authz.PermAudit}, d.handleDownloadTermRecording)
	// WS 端点挂裸 api 组：升级前 Origin→Cookie→权限→归属由 handler 手工完成。
	api.GET("/term/sessions/:id/ws", d.handleTermSessionWS)
}

// ---------------------------------------------------------------------------
// 会话 REST
// ---------------------------------------------------------------------------

type termSessionCreateRequest struct {
	ServerID string `json:"server_id"`
	// GrantID 兼容旧前端（00012）：00017 起不再要求携带，带了也只在服务端
	// 作为查找目标（归属校验不变），不再「消费」。
	GrantID string `json:"grant_id"`
	Cols    *int   `json:"cols"`
	Rows    *int   `json:"rows"`
}

func (d *Deps) handleCreateTermSession(c *gin.Context) {
	if !d.requireStore(c) {
		return
	}
	var req termSessionCreateRequest
	if !d.decodeJSON(c, &req) {
		return
	}
	if _, err := uuid.Parse(req.ServerID); err != nil {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "server_id must be a uuid")
		return
	}
	cols, rows := 120, 40
	if req.Cols != nil {
		cols = *req.Cols
	}
	if req.Rows != nil {
		rows = *req.Rows
	}
	if cols < 10 || cols > 500 {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "cols must be between 10 and 500")
		return
	}
	if rows < 4 || rows > 200 {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "rows must be between 4 and 200")
		return
	}
	user, ok := userFromContext(c)
	if !ok {
		writeError(c, apierr.AuthRequired, "authentication required")
		return
	}
	server, err := d.Store.Servers().Get(c.Request.Context(), req.ServerID)
	if err != nil {
		d.handleStoreError(c, err, apierr.ServerNotFound)
		return
	}
	// 三期（N1，契约 2.8.6）：仅 access_proto=ssh 的网络设备可开终端；
	// telnet 返回 400 TERM_UNSUPPORTED（v1 不做 telnet 终端桥）。
	// 请求语义错误（400）优先于服务可用性（500）判定。
	if server.DeviceKind == store.DeviceKindNetworkDevice &&
		server.AccessProto == store.AccessProtoTelnet {
		writeAPIError(c, http.StatusBadRequest, apierr.TermUnsupported,
			"telnet access has no terminal support")
		return
	}
	// 认证方式能力先于授权判定：WinRM 无 PTY，请求本身不被支持。
	if server.AuthMethod == store.AuthMethodPasswordNTLM ||
		server.AuthMethod == store.AuthMethodPasswordBasic {
		writeAPIError(c, http.StatusBadRequest, apierr.TermUnsupported,
			"auth method has no pty support")
		return
	}
	if d.Term == nil {
		writeError(c, apierr.Internal, "terminal manager unavailable")
		return
	}
	// 契约 12.3 第 11 条：仅一个启用管理员/审批者时处于降级模式，不得开
	// 终端（fail-closed）。
	if !d.requireSecondApprover(c, authz.PermTerminal, "terminal.session") {
		return
	}
	// 00012/00017：交互会话必须叠加他人批准的有效 grant（职责分离）。
	//
	// 授权查找先于「同服务器已有活动会话」预检：没有有效授权的用户先得到
	// 403 TERMINAL_APPROVAL_REQUIRED，不泄露占用者是谁（预检的 409 冲突体
	// 带 holder_display_name，属于服务器占用信息）；00017 起授权不因 409
	// 损失，预检只为避免无谓的建行尝试。Open 内部仍会复查并发/上限，失败
	// 时不产生副作用（无脏会话行、授权保持可用）。
	grant, ok := d.lookupTerminalGrant(c, req.GrantID, server.ID, "term")
	if !ok {
		return
	}
	if active, cerr := d.Store.TerminalSessions().CountActiveByServer(c.Request.Context(), server.ID); cerr != nil {
		d.logHandlerError(c, "term session precheck failed", cerr)
		writeError(c, apierr.Internal, "internal server error")
		return
	} else if active > 0 {
		// 冲突体带占用者显示名（openapi error.details.holder_display_name）：
		// 自己占用自己残留会话时可据此区分，他人占用时提示「谁在用」。
		// 只暴露显示名，不暴露占用者的 id/邮箱等其它字段。
		d.writeSessionConflict(c, apierr.TermSessionExists,
			"server already has an active session", d.termSessionHolder(c.Request.Context(), server.ID))
		return
	}

	// 契约 12.3 第 13 条：记录发起会话的 auth session，logout 时精确关闭。
	// grant.ID 同时落到会话行（审计：本次连接依据哪条授权）。
	session, err := d.Term.OpenForAuthSession(c.Request.Context(), server, user.ID,
		c.GetString("auth_session_id"), grant.ID, cols, rows)
	if err != nil {
		// 00017：授权未被消费，Open 失败无需回滚；termx 建行失败不落行、
		// 建行成功即返回，此路径不留脏行。
		d.writeTermOpenError(c, err)
		return
	}
	// 消费审计在会话行成功建立之后写（detail 带 session_id）：授权查找
	// 成功不代表会话建立（可能 429/409），每条 terminal.grant_consumed 都
	// 必须有对应 session.start。
	d.auditGrantConsumed(c, grant, "term", session.ID)
	c.JSON(http.StatusCreated, gin.H{
		"session": session,
		"ws_url":  "/api/term/sessions/" + session.ID + "/ws",
	})
}

// termSessionHolder 查同服务器活动会话的占用者显示名（409 冲突体用）。
// 不带 filter.UserID——占用检测是系统内部检查而非跨用户读取；只取
// display_name（为空回退 username），不暴露占用者其它字段。查不到
// （会话恰被关闭/用户行缺失）返回空串，冲突体省略该字段。
func (d *Deps) termSessionHolder(ctx context.Context, serverID string) string {
	rows, err := d.Store.TerminalSessions().List(ctx, store.InteractiveSessionFilter{
		Status: store.SessionActive, ServerID: serverID, Limit: 1,
	})
	if err != nil || len(rows) == 0 {
		return ""
	}
	return d.userDisplayName(ctx, rows[0].UserID)
}

// userDisplayName 返回用户的展示名（display_name 优先，空则回退 username）。
func (d *Deps) userDisplayName(ctx context.Context, userID string) string {
	u, err := d.Store.Users().ByID(ctx, userID)
	if err != nil {
		return ""
	}
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// writeSessionConflict 写 409 会话冲突；holder 非空时错误体
// error.details.holder_display_name 携带占用者显示名（openapi）。
func (d *Deps) writeSessionConflict(c *gin.Context, code, message, holder string) {
	e := apierr.New(code, message)
	if holder != "" {
		e.Details = map[string]any{"holder_display_name": holder}
	}
	apierr.Write(c, e)
}

// writeTermOpenError 映射 termx.Open 的哨兵错误（契约 9.6）。ErrSessionExists
// 的 409 与预检路径同形态：错误体 details.holder_display_name 带占用者
// 显示名（termx.ExistsError 携带 server_id；老式裸哨兵无 id 时省略该字段）。
func (d *Deps) writeTermOpenError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, termx.ErrUnsupported):
		writeAPIError(c, http.StatusBadRequest, apierr.TermUnsupported, "auth method has no pty support")
	case errors.Is(err, termx.ErrSessionExists):
		holder := ""
		var exists *termx.ExistsError
		if errors.As(err, &exists) && exists.ServerID != "" {
			holder = d.termSessionHolder(c.Request.Context(), exists.ServerID)
		}
		d.writeSessionConflict(c, apierr.TermSessionExists,
			"server already has an active session", holder)
	case errors.Is(err, termx.ErrSessionLimit):
		writeAPIError(c, http.StatusTooManyRequests, apierr.TermSessionLimit, "terminal session limit reached")
	case errors.Is(err, termx.ErrNoPTYSupport), errors.Is(err, termx.ErrShuttingDown):
		writeAPIError(c, http.StatusServiceUnavailable, apierr.ServiceUnavailable, "terminal service unavailable")
	default:
		d.logHandlerError(c, "term open failed", err)
		writeError(c, apierr.Internal, "internal server error")
	}
}

func (d *Deps) handleListTermSessions(c *gin.Context) {
	if !d.requireStore(c) {
		return
	}
	limit, ok := queryLimit(c)
	if !ok {
		return
	}
	filter := store.InteractiveSessionFilter{Limit: limit}
	// 契约 12.3 第 4 条：非 audit:read 强制只看自己的会话。归属条件经
	// filter.UserID 下沉到 SQL（LIMIT 之前），Go 侧不再二次过滤——否则
	// 他人会话占满 limit 窗口时本人列表为空（同会话目录 12.3 第 3 条）。
	// 用户身份取不到时失败关闭（拒绝而不是空值=不过滤，防止返回全部
	// 用户的会话）。
	if !authz.Allowed(c, authz.PermAudit) {
		user, ok := userFromContext(c)
		if !ok {
			writeError(c, apierr.AuthRequired, "authentication required")
			return
		}
		filter.UserID = user.ID
	}
	if raw := c.Query("status"); raw != "" {
		status := store.InteractiveSessionStatus(raw)
		if status != store.SessionActive && status != store.SessionClosed {
			writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "status must be active or closed")
			return
		}
		filter.Status = status
	}
	if raw := c.Query("server_id"); raw != "" {
		if _, err := uuid.Parse(raw); err != nil {
			writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "server_id must be a uuid")
			return
		}
		filter.ServerID = raw
	}
	items, err := d.Store.TerminalSessions().List(c.Request.Context(), filter)
	if err != nil {
		d.handleStoreError(c, err, apierr.TermSessionNotFound)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// ---------------------------------------------------------------------------
// 录制 REST
// ---------------------------------------------------------------------------

// termRecordingItem 对应 OpenAPI TerminalRecording schema。
type termRecordingItem struct {
	ID           string     `json:"id"`
	ServerID     string     `json:"server_id"`
	ServerName   string     `json:"server_name"`
	OS           string     `json:"os"`
	Username     string     `json:"username"`
	BytesWritten int64      `json:"bytes_written"`
	StartedAt    time.Time  `json:"started_at"`
	EndedAt      *time.Time `json:"ended_at"`
	CreatedAt    time.Time  `json:"created_at"`
}

func (d *Deps) handleListTermRecordings(c *gin.Context) {
	if !d.requireStore(c) {
		return
	}
	limit, ok := queryLimit(c)
	if !ok {
		return
	}
	// 有录制文件的已结束会话（openapi：status=closed 且 recording_file 非空）。
	// 契约 12.3 第 4 条：非 audit:read 的归属过滤下沉到 SQL（filter.UserID），
	// Go 侧不再按 user_id 二次过滤。身份取不到时失败关闭（拒绝而不是
	// 空值=不过滤）。
	filter := store.InteractiveSessionFilter{
		Status: store.SessionClosed,
		Limit:  limit,
	}
	if !authz.Allowed(c, authz.PermAudit) {
		user, ok := userFromContext(c)
		if !ok {
			writeError(c, apierr.AuthRequired, "authentication required")
			return
		}
		filter.UserID = user.ID
	}
	items, err := d.Store.TerminalSessions().List(c.Request.Context(), filter)
	if err != nil {
		d.handleStoreError(c, err, apierr.TermSessionNotFound)
		return
	}
	out := make([]termRecordingItem, 0, len(items))
	for _, s := range items {
		if !s.HasRecording {
			continue
		}
		out = append(out, termRecordingItem{
			ID:           s.ID,
			ServerID:     s.ServerID,
			ServerName:   s.ServerName,
			OS:           string(s.ServerOS),
			Username:     s.Username,
			BytesWritten: s.BytesWritten,
			StartedAt:    s.StartedAt,
			EndedAt:      s.EndedAt,
			CreatedAt:    s.CreatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

func (d *Deps) handleDownloadTermRecording(c *gin.Context) {
	if !d.requireStore(c) {
		return
	}
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "id must be a uuid")
		return
	}
	session, err := d.Store.TerminalSessions().Get(c.Request.Context(), id)
	if err != nil {
		d.handleStoreError(c, err, apierr.TermSessionNotFound)
		return
	}
	if !session.HasRecording {
		writeAPIError(c, http.StatusNotFound, apierr.RecordingNotFound, "session has no recording")
		return
	}
	// 契约 12.3 第 4 条：owner 或 auditor；其他用户一律 404（不泄露存在性）。
	me := c.GetString("user_id")
	if session.UserID != me {
		if !authz.Allowed(c, authz.PermAudit) {
			writeAPIError(c, http.StatusNotFound, apierr.RecordingNotFound, "recording not found")
			return
		}
		d.auditEvent(c, "session.recording_download", "terminal_session", session.ID, map[string]any{
			"owner_id": session.UserID, "server_id": session.ServerID,
		})
	}
	dir := d.recordingsDir()
	// 文件名即会话 UUID（DB 行校验过的 <uuid>.cast，无用户可控拼接）。
	path := filepath.Join(dir, session.ID+".cast")
	f, err := os.Open(path)
	if err != nil {
		d.logHandlerError(c, "recording file unavailable", err)
		writeAPIError(c, http.StatusBadGateway, apierr.RecordingUnavailable, "recording file unavailable")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeAPIError(c, http.StatusBadGateway, apierr.RecordingUnavailable, "recording file unavailable")
		return
	}
	// ServeContent 处理 Range/条件请求并防止越界读取；Content-Type 固定。
	c.Header("Content-Type", asciicastContentType)
	c.Header("X-Content-Type-Options", "nosniff")
	http.ServeContent(c.Writer, c.Request, session.ID+".cast", info.ModTime(), f)
}

// recordingsDir 返回录制目录（默认 <DataDir>/recordings，契约 4.13）。
func (d *Deps) recordingsDir() string {
	if d.Config != nil && d.Config.RecordingsDir != "" {
		return d.Config.RecordingsDir
	}
	return "./data/recordings"
}

// ---------------------------------------------------------------------------
// 终端 WebSocket
// ---------------------------------------------------------------------------

// termWSUpgrader 只接受 opsmind-term-v1 子协议；Origin 已在升级前精确校验。
var termWSUpgrader = websocket.Upgrader{
	Subprotocols:    []string{termWSSubprotocol},
	ReadBufferSize:  wsReadBufferSize,
	WriteBufferSize: wsReadBufferSize,
	CheckOrigin:     func(*http.Request) bool { return true },
}

// termWSConn 把 gorilla/websocket 适配为 termx.Conn（契约 5.13），
// 并实现 30s ping / 90s pong deadline 心跳（契约 6.4）。
type termWSConn struct {
	conn *websocket.Conn
}

func (a *termWSConn) ReadJSON(v any) error  { return a.conn.ReadJSON(v) }
func (a *termWSConn) WriteJSON(v any) error { return a.conn.WriteJSON(v) }
func (a *termWSConn) SetReadLimit(n int64)  { a.conn.SetReadLimit(n) }
func (a *termWSConn) Close() error {
	// Close 帧与关闭提示 best effort；心跳 goroutine 随连接错误退出。
	_ = a.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	return a.conn.Close()
}

// startHeartbeat 启动 30s ping 循环与 90s pong 读超时；连接关闭后退出。
func (a *termWSConn) startHeartbeat() {
	_ = a.conn.SetReadDeadline(time.Now().Add(wsPongTimeout))
	a.conn.SetPongHandler(func(string) error {
		return a.conn.SetReadDeadline(time.Now().Add(wsPongTimeout))
	})
	go func() {
		ticker := time.NewTicker(wsPingInterval)
		defer ticker.Stop()
		for range ticker.C {
			if err := a.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
				return
			}
		}
	}()
}

func (d *Deps) handleTermSessionWS(c *gin.Context) {
	// 1. Origin 精确匹配（originCheck 中间件不覆盖 GET，须自行校验）。
	origin := c.GetHeader("Origin")
	if d.Config == nil || !d.Config.OriginAllowed(origin) {
		writeError(c, apierr.OriginForbidden, "origin not allowed")
		return
	}
	// 2. opsmind_session Cookie 鉴权。
	if d.Auth == nil {
		writeError(c, apierr.Internal, "authentication unavailable")
		return
	}
	raw, err := c.Cookie(sessionCookieName)
	if err != nil || raw == "" {
		writeError(c, apierr.AuthRequired, "authentication required")
		return
	}
	user, authSession, err := d.Auth.AuthenticateSession(c.Request.Context(), raw)
	if err != nil {
		if errors.Is(err, auth.ErrAuthRequired) {
			writeError(c, apierr.AuthRequired, "authentication required")
			return
		}
		d.logHandlerError(c, "authenticate failed", err)
		writeError(c, apierr.Internal, "internal server error")
		return
	}
	// must_change 门在 WS 手工鉴权路径同样生效（契约 12.3 第 2 条三处共用）。
	if user.MustChangePassword {
		writeErrorStatus(c, http.StatusForbidden, "PASSWORD_CHANGE_REQUIRED", "password change required")
		return
	}
	// 3. 业务校验：会话存在且 active 且属于当前用户。
	if d.Term == nil || !d.requireStore(c) {
		writeError(c, apierr.Internal, "terminal manager unavailable")
		return
	}
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		writeAPIError(c, http.StatusBadRequest, apierr.ValidationFailed, "id must be a uuid")
		return
	}
	session, err := d.Store.TerminalSessions().Get(c.Request.Context(), id)
	if err != nil {
		d.handleStoreError(c, err, apierr.TermSessionNotFound)
		return
	}
	if !authz.Has(user.Role, authz.PermTerminal) {
		d.writeForbidden(c, user, authz.PermTerminal)
		return
	}
	if session.Status != store.SessionActive {
		writeAPIError(c, http.StatusConflict, apierr.Conflict, "session is not active")
		return
	}
	// 非 owner 一律 404（不泄露会话存在性；契约 12.3 第 4 条）。
	if session.UserID != user.ID {
		writeAPIError(c, http.StatusNotFound, apierr.TermSessionNotFound, "session not found")
		return
	}
	// 4. 子协议必须是 opsmind-term-v1。
	if !hasSubprotocol(c, termWSSubprotocol) {
		writeAPIError(c, http.StatusBadRequest, apierr.TermWSProtocol, "subprotocol opsmind-term-v1 is required")
		return
	}
	// 5. 升级 101。
	ws, err := termWSUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		// Upgrade 已写非 101 响应；此处只记日志。
		d.logHandlerError(c, "ws upgrade failed", err)
		return
	}
	conn := &termWSConn{conn: ws}
	conn.startHeartbeat()

	// 解密凭据并构造 SSH 目标；明文只在本次调用的栈内存在。
	server, err := d.Store.Servers().Get(c.Request.Context(), session.ServerID)
	if err != nil {
		_ = conn.WriteJSON(termx.Frame{Type: "error", Code: apierr.TermConnectFailed, Message: "server unavailable"})
		_ = conn.WriteJSON(termx.Frame{Type: "closed", Reason: "error"})
		_ = conn.Close()
		return
	}
	target, err := d.sshTarget(server)
	if err != nil {
		d.logHandlerError(c, "build ssh target failed", err)
		_ = conn.WriteJSON(termx.Frame{Type: "error", Code: apierr.TermConnectFailed, Message: termx.DescribeDialError(err)})
		_ = conn.WriteJSON(termx.Frame{Type: "closed", Reason: "error"})
		_ = conn.Close()
		return
	}
	// Attach 内部完成 PTY 拨号与完整生命周期收尾；连接由 termx 关闭。
	if err := d.Term.AttachForAuthSession(conn, session.ID, user.ID, authSession.ID, requestIDOf(c), d.requestIP(c), target); err != nil {
		if errors.Is(err, termx.ErrConnectFailed) {
			// 拨号失败：manager 已写 error/closed 帧、把会话行收尾为 error
			// 并关闭连接。00017 起授权不因失败尝试被消费，无需回滚；error
			// 行不占活动会话计数，重试不受影响。
			return
		}
		// 升级已完成的失败：错误帧 + closed 帧（契约 6.4 生命周期）。
		if errors.Is(err, termx.ErrNotActive) {
			_ = conn.WriteJSON(termx.Frame{Type: "error", Code: apierr.Conflict, Message: "session is not active"})
		} else {
			_ = conn.WriteJSON(termx.Frame{Type: "error", Code: apierr.TermConnectFailed, Message: termx.DescribeDialError(err)})
		}
		_ = conn.WriteJSON(termx.Frame{Type: "closed", Reason: "error"})
		_ = conn.Close()
	}
}

// hasSubprotocol 判断请求声明的子协议是否包含目标值。
func hasSubprotocol(c *gin.Context, want string) bool {
	for _, p := range websocket.Subprotocols(c.Request) {
		if p == want {
			return true
		}
	}
	return false
}
