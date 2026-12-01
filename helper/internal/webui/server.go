package webui

// webui：浏览器控制台。helper 启动后即对外开放，同网段的任意设备
// 打开 http://<helper 所在 IP>:<端口>/ 就是完整控制台。
//
// 前端全部内嵌在 helper.exe 里（go:embed），不依赖外网 CDN，也不缺文件。
//
// 鉴权：除静态资源外，所有 /api/* 都必须先登录（httpOnly Cookie 里的会话令牌）。
// 角色分三档 —— 观察者(1) 只能看，普通用户(2) 可操作，管理员(3) 另有账号与机器管理。
// 机器是否可见由 bots.min_role 决定：能看 = 角色 >= min_role。
//
// 路由（挂在主 HTTP mux 上）：
//
//	/                      前端静态资源（公开，登录页也在其中）
//	POST /api/login        登录
//	POST /api/logout       登出（撤销当前会话）
//	GET  /api/me           当前身份
//	GET  /api/bots         在线机器列表（按角色过滤，含上下文数量概况）
//	GET  /api/logs         日志读取（program / bots / botlog）
//	GET  /api/events       接入/接续/释放的播报历史（按机器等级过滤）
//	/api/term              终端桥接（WebSocket，按上下文路由，输入锁独占）
//	插件功能（features/*）：见 features.go 导入清单与各功能包注释（当前：file 文件传输）
//	见 context_api.go：/api/bots/{id}/ctx、/api/ctx/*、/api/me/*（申请 / 授权 / 默认可看 / 我的上下文）
//	见 replay_api.go：/api/replay/settings（命令历史回放保留策略，管理员）
//	见 chat.go：/api/chat/*（公共运维聊天室：历史、发送、文件、撤回、WebSocket 推送）
//	见 admin.go：/api/users*、/api/bots/all、机器分级与备注
//	见 audit_api.go：/api/audit（审计日志，仅管理员）

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"remoteassist-helper/internal/auth"
	"remoteassist-helper/internal/core"
	"remoteassist-helper/internal/store"
	"remoteassist-helper/internal/webui/feat"
	"remoteassist-helper/logx"
	"remoteassist-helper/protocol"
)

//go:embed assets
var assetsFS embed.FS

// asset 一份内嵌静态资源：原始字节 + 可选预压缩字节。
// 压缩在启动时做一次（资源已编进 exe，不可能再变），请求路径上零开销。
type asset struct {
	data []byte
	gz   []byte
}

// gzipMinSize 小于这个体积的文件（图标、favicon 之类）压缩收益抵不上头部开销
const gzipMinSize = 1024

// serveAssets 内嵌静态资源。
//
// 资源编进 exe 后修改时间恒为零，http.FileServer 既不给 Last-Modified 也不给
// ETag，浏览器每次刷新只能整包重下（xterm.js + app.css 就近 340KB）。
// 这里用「全部资源内容的哈希」当 ETag：同一次构建内所有文件共用一个版本号，
// 重新编译后整包失效；配合 no-cache，刷新时走 304，不再重传正文。
//
// 另外对文本资源（js/css/html/svg）在启动时预压缩一份 gzip：控制台常经 VPN 或
// 手机网络访问，原始 xterm.js 近 300KB，压缩后约 1/4。gzip 变体用独立 ETag，
// 避免代理把两种编码当同一份缓存。
func serveAssets(fsys fs.FS) http.Handler {
	stamp := assetStamp(fsys)
	assets := make(map[string]asset, 32)
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		assets[p] = asset{data: data, gz: gzipAsset(p, data)}
		return nil
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if name == "" || name == "." {
			name = "index.html"
		}
		a, ok := assets[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Cache-Control", "no-cache")
		h.Set("Vary", "Accept-Encoding")
		// ServeContent 负责 Content-Type（按扩展名）、Content-Length、HEAD 与 304
		if a.gz != nil && acceptsGzip(r.Header.Get("Accept-Encoding")) {
			h.Set("Content-Encoding", "gzip")
			h.Set("ETag", `"`+stamp+`-gz"`)
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(a.gz))
			return
		}
		h.Set("ETag", `"`+stamp+`"`)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(a.data))
	})
}

// gzipAsset 预压缩文本资源；压完不比原文小（或本来就不是文本）时返回 nil，
// 请求时回落到原始字节。
func gzipAsset(name string, data []byte) []byte {
	if len(data) < gzipMinSize || !compressible(name) {
		return nil
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil
	}
	if _, err := zw.Write(data); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil || buf.Len() >= len(data) {
		return nil
	}
	return buf.Bytes()
}

// compressible 按扩展名判断是否值得压缩（已经压过的图片/字体不在此列）
func compressible(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".css", ".html", ".svg", ".json", ".map", ".txt":
		return true
	}
	return false
}

// acceptsGzip 解析 Accept-Encoding，q=0 视为明确拒绝
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			continue
		}
		for _, p := range fields[1:] {
			p = strings.TrimSpace(p)
			if p == "q=0" || p == "q=0.0" || p == "q=0.00" || p == "q=0.000" {
				return false
			}
		}
		return true
	}
	return false
}

// assetStamp 按路径排序后把内嵌资源整体哈希成 16 位十六进制串。
func assetStamp(fsys fs.FS) string {
	sum := sha256.New()
	// fs.WalkDir 保证按字典序遍历，同一份资源每次构建得到同一个值
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		sum.Write([]byte(p))
		sum.Write([]byte{0})
		sum.Write(data)
		return nil
	})
	return hex.EncodeToString(sum.Sum(nil))[:16]
}

// Server Web 控制台
type Server struct {
	m        *core.Manager
	prog     *logx.ProgramLog
	st       *store.Store
	auth     *auth.Authenticator
	up       websocket.Upgrader
	chat     *chatHub
	filesDir string // 聊天室文件存放目录（文件名即 file_id）
	// 聊天室频率限制（按账号）：发言防止脚本刷屏，上传防止反复塞大文件
	sendLimit   *rateLimiter
	uploadLimit *rateLimiter
}

// Register 把 Web 控制台挂到 mux 上。
// filesDir 是聊天室文件目录，由调用方按部署位置决定；目录不存在时在首次上传时创建。
func Register(mux *http.ServeMux, m *core.Manager, prog *logx.ProgramLog,
	st *store.Store, a *auth.Authenticator, filesDir string) *Server {
	s := &Server{m: m, prog: prog, st: st, auth: a, filesDir: filesDir}
	s.up = websocket.Upgrader{CheckOrigin: s.sameOrigin}

	static, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		prog.Error("Web 控制台静态资源不可用: %v", err)
		return s
	}
	mux.Handle("/", serveAssets(static))

	// 登录态
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.Handle("POST /api/logout", a.RequireAuth(http.HandlerFunc(s.handleLogout)))
	mux.Handle("GET /api/me", a.RequireAuth(http.HandlerFunc(s.handleMe)))

	// 机器（按身份过滤）
	mux.Handle("GET /api/bots", a.RequireAuth(http.HandlerFunc(s.handleBots)))
	mux.Handle("GET /api/logs", a.RequireAuth(http.HandlerFunc(s.handleLogs)))
	mux.Handle("/api/term", a.RequireAuth(http.HandlerFunc(s.handleTerm)))

	// 播报
	mux.Handle("GET /api/events", a.RequireAuth(http.HandlerFunc(s.handleEvents)))

	// 公共运维聊天室：历史 / 发送 / 撤回 / 实时推送（见 chat.go）
	s.registerChat(mux)

	// 操作上下文：列上下文 / 打开自己的上下文 / 申请 / 授权 / 默认可看
	mux.Handle("GET /api/bots/{id}/ctx", a.RequireAuth(http.HandlerFunc(s.handleCtxList)))
	mux.Handle("POST /api/bots/{id}/ctx", a.RequireAuth(http.HandlerFunc(s.handleCtxOpen)))
	mux.Handle("POST /api/ctx/{ctxID}/request", a.RequireAuth(http.HandlerFunc(s.handleCtxRequest)))
	mux.Handle("GET /api/ctx/requests", a.RequireAuth(http.HandlerFunc(s.handleCtxRequests)))
	mux.Handle("POST /api/ctx/requests/{id}/answer", a.RequireAuth(http.HandlerFunc(s.handleCtxAnswer)))
	mux.Handle("GET /api/ctx/grants", a.RequireAuth(http.HandlerFunc(s.handleCtxGrants)))
	mux.Handle("POST /api/ctx/grants/{id}/revoke", a.RequireAuth(http.HandlerFunc(s.handleCtxRevoke)))
	mux.Handle("POST /api/me/watch-default", a.RequireAuth(http.HandlerFunc(s.handleWatchDefault)))
	mux.Handle("GET /api/me/contexts", a.RequireAuth(http.HandlerFunc(s.handleMyContexts)))
	// 自己的资料与口令（设置面板用，见 me_api.go）
	mux.Handle("POST /api/me/profile", a.RequireAuth(http.HandlerFunc(s.handleProfile)))
	mux.Handle("POST /api/me/password", a.RequireAuth(http.HandlerFunc(s.handlePassword)))

	// 文件传输等插件功能（features/*）：从注册表统一挂载，新增功能不改这里
	feat.MountAll(feat.Deps{M: m, Prog: prog, St: st, Auth: a}, mux)

	// 机器管理（仅管理员）
	mux.Handle("GET /api/bots/all", a.RequireAdmin(http.HandlerFunc(s.handleBotsAll)))
	mux.Handle("POST /api/bots/{id}/min-role", a.RequireAdmin(http.HandlerFunc(s.handleBotMinRole)))
	mux.Handle("POST /api/bots/{id}/note", a.RequireAdmin(http.HandlerFunc(s.handleBotNote)))
	mux.Handle("POST /api/bots/{id}/token-reset", a.RequireAdmin(http.HandlerFunc(s.handleBotTokenReset)))

	// 账号管理（仅管理员）
	mux.Handle("GET /api/users", a.RequireAdmin(http.HandlerFunc(s.handleUserList)))
	mux.Handle("POST /api/users", a.RequireAdmin(http.HandlerFunc(s.handleUserCreate)))
	mux.Handle("POST /api/users/{id}/role", a.RequireAdmin(http.HandlerFunc(s.handleUserRole)))
	mux.Handle("POST /api/users/{id}/password", a.RequireAdmin(http.HandlerFunc(s.handleUserPassword)))
	mux.Handle("POST /api/users/{id}/disabled", a.RequireAdmin(http.HandlerFunc(s.handleUserDisabled)))
	mux.Handle("DELETE /api/users/{id}", a.RequireAdmin(http.HandlerFunc(s.handleUserDelete)))
	// 审计日志（仅管理员，见 audit_api.go）
	mux.Handle("GET /api/audit", a.RequireAdmin(http.HandlerFunc(s.handleAuditList)))

	// 命令历史回放保留策略（仅管理员）
	mux.Handle("GET /api/replay/settings", a.RequireAdmin(http.HandlerFunc(s.handleReplayGet)))
	mux.Handle("POST /api/replay/settings", a.RequireAdmin(http.HandlerFunc(s.handleReplaySet)))

	prog.Info("Web 控制台已挂载（登录鉴权已启用）")
	return s
}

// SecurityHeaders 给控制台响应统一加上安全头。
// 前端资源全部内嵌在同源里，没有外链，所以 CSP 可以收得很紧：
// 只允许同源脚本与样式、data: 图片（登录页的 favicon）以及 ws/wss 连接。
func SecurityHeaders(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob:; connect-src 'self' ws: wss:; " +
		"object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// sameOrigin 收紧 WebSocket 的跨站限制：
// 非浏览器的 WebSocket 客户端不带 Origin（放行），带 Origin 的必须与请求同源。
func (s *Server) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// ---------- 登录态 ----------

// sessionInfo 下发给前端的当前身份
type sessionInfo struct {
	UserID       int64  `json:"user_id"` // 前端据此判断「哪些聊天气泡是自己的」
	Username     string `json:"username"`
	DisplayName  string `json:"display_name"`
	Role         int    `json:"role"`
	RoleName     string `json:"role_name"`
	CanOperate   bool   `json:"can_operate"`
	WatchDefault bool   `json:"watch_default"` // 用户级「默认可看」是否开启
	// MustChangePassword 当前口令是初始口令或被管理员重置过，前端据此弹「强制改密」
	MustChangePassword bool `json:"must_change_password"`
}

func newSessionInfo(id *auth.Identity) sessionInfo {
	return sessionInfo{
		UserID:             id.UserID,
		Username:           id.Username,
		DisplayName:        id.DisplayName,
		Role:               id.Role,
		RoleName:           store.RoleName(id.Role),
		CanOperate:         id.CanOperate(),
		MustChangePassword: id.MustChangePassword,
	}
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	info := newSessionInfo(id)
	info.WatchDefault = s.st.WatchDefault(id.UserID)
	writeJSON(w, info)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	ip := auth.ClientIP(r)
	token, id, err := s.auth.Login(in.Username, in.Password, ip, r.UserAgent())
	if err != nil {
		status := http.StatusUnauthorized
		switch {
		case errors.Is(err, auth.ErrDisabled):
			status = http.StatusForbidden
		case errors.Is(err, auth.ErrTooManyAttempts):
			status = http.StatusTooManyRequests
		}
		s.prog.Info("登录失败: 账号=%s IP=%s 原因=%s",
			store.NormalizeUsername(in.Username), ip, err.Error())
		writeError(w, status, err.Error())
		return
	}
	s.auth.SetSessionCookie(w, token)
	s.prog.Info("登录成功: 账号=%s 角色=%s IP=%s", id.Username, store.RoleName(id.Role), ip)
	writeJSON(w, newSessionInfo(id))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	if err := s.auth.Logout(id, auth.ClientIP(r)); err != nil {
		s.prog.Error("登出失败: %v", err)
	}
	auth.ClearSessionCookie(w)
	writeJSON(w, map[string]string{"status": "ok"})
}

// ---------- 机器列表（按角色过滤） ----------

func (s *Server) handleBots(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	minRoles, err := s.st.MinRoles()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取机器等级失败: "+err.Error())
		return
	}
	list := s.m.BotInfos()
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })

	visible := make([]core.BotInfo, 0, len(list))
	for _, b := range list {
		min, ok := minRoles[b.ID]
		if !ok {
			min = store.DefaultBotMinRole
		}
		if id.Role >= min {
			visible = append(visible, b)
		}
	}
	writeJSON(w, visible)
}

// ---------- 日志 ----------

// handleLogs 读取日志：?kind=program|bots|bot[&id=<botID>]
//
// 权限：程序日志任意已登录身份可看；机器总表与单机录像按机器等级门禁
// （bots.log 含全部连过的机器，属普通用户起步）。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	q := r.URL.Query()

	var (
		text string
		err  error
	)
	switch q.Get("kind") {
	case "program":
		text, err = s.prog.Read()
	case "bots":
		if id.Role < store.RoleOperator {
			writeError(w, http.StatusForbidden, "观察者无权查看机器总表")
			return
		}
		text, err = s.m.BotsLog().Read()
	case "bot":
		botID := q.Get("id")
		if botID == "" {
			writeError(w, http.StatusBadRequest, "缺少参数 id")
			return
		}
		if id.Role < s.st.MinRoleOf(botID) {
			writeError(w, http.StatusForbidden, "无权查看该机器的终端录像")
			return
		}
		text, err = logx.ReadBotLog(s.m.LogDir(), botID)
	default:
		writeError(w, http.StatusBadRequest, "未知的日志类型")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]string{"text": text})
}

// ---------- 小工具 ----------

// 写 JSON / 解析请求体的通用小工具：实现在 feat 包（插件与 webui 共用同一份），
// 这里仅做别名，让 webui 内尚未迁移的 handler 继续用同样的名字，避免两处维护。
var (
	writeJSON       = feat.WriteJSON
	writeJSONStatus = feat.WriteJSONStatus
	writeError      = feat.WriteError
	decodeBody      = feat.DecodeBody
)

// ---------- 浏览器终端桥接 ----------

// wsInput 浏览器 → 服务端
type wsInput struct {
	Type string `json:"type"` // input | resize
	Data string `json:"data"` // input：base64 编码的按键字节
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// wsOutput 服务端 → 浏览器。
// Type 除 ready/output/bye/error 外，还会直接落 core 的控制消息类型
// （granted / revoked / opened / failed），前端按同一字段分派。
type wsOutput struct {
	Type      string `json:"type"`
	Data      string `json:"data"` // output：base64 的终端字节
	Text      string `json:"text"`
	Mode      string `json:"mode"`       // ready：operator | observer（当前是否持有输入锁）
	Role      string `json:"role"`       // ready：owner | operate | watch
	CtxID     string `json:"ctx_id"`     // 本条消息所属的操作上下文
	OwnerName string `json:"owner_name"` // 上下文所有者的展示名
	Holder    string `json:"holder"`     // 当前输入持有者展示名
}

// authSubscriber 把登录身份转成终端接入者身份（权限已由 AccessModeFor 判定）。
func authSubscriber(id *auth.Identity) core.Subscriber {
	display := id.DisplayName
	if display == "" {
		display = id.Username
	}
	return core.Subscriber{
		Kind:     core.SubBrowser,
		UserID:   id.UserID,
		Username: id.Username,
		Display:  display,
	}
}

// coreRole 把 store 的访问模式翻成 core 的订阅角色
func coreRole(mode string) string {
	switch mode {
	case store.ModeOwner:
		return core.SubOwner
	case store.ModeOperate:
		return core.SubOperate
	default:
		return core.SubWatch
	}
}

// recheckEvery 每多少个心跳周期复查一次登录态与权限（1 秒/周期）
const recheckEvery = 5

// byeText 订阅通道被关闭时的结束语：
// 机器下线与「上下文结束 / 授权被收回」都会走到这里，用是否有该机器区分。
func (s *Server) byeText(botID string) string {
	if s.m.Get(botID) == nil {
		return "该机器已下线"
	}
	return "连接已结束"
}

// ctrlOutput 把 core 的控制消息转成下发给浏览器的消息
func ctrlOutput(cm core.ControlMsg, ctxID, role, ownerName string) wsOutput {
	return wsOutput{
		Type:      cm.Type,
		Text:      cm.Text,
		Holder:    cm.Holder,
		CtxID:     ctxID,
		Role:      role,
		OwnerName: ownerName,
	}
}

// flushCtrl 把缓冲里还剩的控制消息发完。
// 被收回输入权时 core 会「先投递 revoked、再关闭输出通道」，
// 两者同时就绪时 select 是随机选的，所以关通道后要补发一次，免得用户看不到原因。
func flushCtrl(sub *core.Subscription, ctxID, role, ownerName string, send func(wsOutput) error) {
	for {
		select {
		case cm := <-sub.Ctrl:
			if err := send(ctrlOutput(cm, ctxID, role, ownerName)); err != nil {
				return
			}
		default:
			return
		}
	}
}

// ctxInputHolder 取某条上下文当前的输入持有者展示名（用于 ready 消息）
func ctxInputHolder(b *core.BOT, ctxID string) string {
	for _, v := range b.CtxViews() {
		if v.ID == ctxID {
			return v.InputName
		}
	}
	return ""
}

// handleTerm 浏览器终端桥接：/api/term?bot=<botID>&ctx=<ctxID>。
//
// 一条连接只说一条操作上下文：owner 实时收发、operate 被授权后可接续、watch 只读按段同步。
// 未带 ctx 时落到「我自己的上下文」（观察者没有上下文，直接拒绝）。
//
// 输入是独占的：只有当前持有输入锁的人（sub.Input 初值 + granted/revoked 跟踪）才能写。
// 长连接不会自动重放鉴权，所以这里周期性复查：会话被撤销、机器等级调高、
// 或该上下文的访问授权被收回时，立即断开。
func (s *Server) handleTerm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	botID := r.URL.Query().Get("bot")
	ctxID := r.URL.Query().Get("ctx")

	if botID == "" {
		writeError(w, http.StatusBadRequest, "缺少参数 bot")
		return
	}
	if id.Role < s.st.MinRoleOf(botID) {
		writeError(w, http.StatusForbidden, "无权访问该机器")
		return
	}

	// 没带 ctx：落到我自己的上下文（不存在则创建）；观察者没有上下文可言。
	if ctxID == "" {
		if !id.CanOperate() {
			writeError(w, http.StatusForbidden, "观察者没有自己的操作上下文")
			return
		}
		c, err := s.st.CreateOrGetContext(botID, id.UserID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "创建上下文失败: "+err.Error())
			return
		}
		ctxID = c.ID
	}

	// 先按账号 + 角色判定访问模式，再看机器是否在线（避免对无权者泄露在线状态）
	mode := s.st.AccessModeFor(ctxID, id.UserID, id.Role)
	if mode == store.ModeNone {
		writeError(w, http.StatusForbidden, "无权访问该上下文")
		return
	}
	// 观察者即使被授权也只读，不能拿 owner 级通道
	if !id.CanOperate() {
		mode = store.ModeWatch
	}
	ctx, err := s.st.GetContext(ctxID)
	if err != nil {
		writeError(w, http.StatusNotFound, "上下文不存在或已结束")
		return
	}

	conn, err := s.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	/* 会话失效（改口令 / 被踢下线 / 过期）后这条长连接也要断；
	   4001 是与前端的约定：收到就弹回登录页，而不是继续重连。 */
	stopWatch := feat.WatchSession(func() bool { return s.auth.Valid(id.SID) }, func() {
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(4001, "登录状态已失效"), time.Now().Add(time.Second))
		_ = conn.Close()
	})
	defer stopWatch()

	b := s.m.Get(botID)
	if b == nil {
		_ = conn.WriteJSON(wsOutput{Type: "error", Text: "机器不在线: " + botID})
		return
	}

	// 补齐内存态里的 owner 信息（被控端遗留的上下文可能还没登记 owner）
	b.EnsureCtx(ctxID, ctx.OwnerID, ctx.OwnerName)

	// 命令历史回放：内存回放为空时（helper 重启过 / 机器重连过），用库里保存的
	// 历史段打底，接入者一上来就能看到上次的终端画面。每个上下文只播种一次。
	if segs, err := s.st.RecentSegments(ctxID, core.OutHistoryLimit); err == nil {
		b.SeedCtxReplay(ctxID, segs)
	}

	var wmu sync.Mutex
	send := func(msg wsOutput) error {
		wmu.Lock()
		defer wmu.Unlock()
		return conn.WriteJSON(msg)
	}

	role := coreRole(mode)
	sub := b.SubscribeCtx(ctxID, authSubscriber(id), role)
	defer sub.Close()
	b.Log().Sys("Web 控制台接入上下文 %s（%s）", ctxID, id.Username)
	s.prog.Info("Web 控制台接入 bot %s 上下文 %s，账号 %s（%s / %s）",
		botID, ctxID, id.Username, store.RoleName(id.Role), role)

	// 只有 owner 负责开启被控端的 shell：watch / operate 复用 owner 建好的会话，
	// 免得观看者接入时把 owner 的终端尺寸带偏（operate 会在获得输入权后自行 resize）。
	// 带上 DB 记录的 cwd 与最大段序号：bot 重启后 shell 已消失，被控端据此把新 shell
	// 建在原工作目录，并从该序号之后继续计数，保证回放顺序跨重启仍然正确。
	if role == core.SubOwner {
		if err := b.Send(&protocol.Message{
			Type:  protocol.TypeCtxOpen,
			CtxID: ctxID,
			Cwd:   ctx.Cwd,
			Seq:   s.st.LastSeq(ctxID),
		}); err != nil {
			return
		}
	}

	// holds：本条连接当前是否持有输入锁；随 granted / revoked 变化
	holds := atomic.Bool{}
	holds.Store(sub.Input)
	holderText := func() string {
		if holds.Load() {
			return "operator"
		}
		return "observer"
	}
	if err := send(wsOutput{
		Type:      "ready",
		Mode:      holderText(),
		Role:      role,
		CtxID:     ctxID,
		OwnerName: sub.OwnerName,
		Holder:    ctxInputHolder(b, ctxID),
	}); err != nil {
		return
	}

	readDone := make(chan struct{})

	// 浏览器 → bot：按键输入 / 尺寸变化。输入按输入锁放行；尺寸只让实时角色改。
	go func() {
		defer close(readDone)
		for {
			var in wsInput
			if err := conn.ReadJSON(&in); err != nil {
				return
			}
			switch in.Type {
			case "input":
				// 只看「当前是否持有输入锁」：观看者被授权接续后，core 会同步把它升级为
				// operate 并推送 granted，holds 随之变 true；握手时冻结的 role 不能再用。
				if !holds.Load() {
					continue
				}
				p, err := protocol.DecodeB64(in.Data)
				if err != nil {
					continue
				}
				if err := b.Send(&protocol.Message{
					Type: protocol.TypeInput, CtxID: ctxID, Data: protocol.EncodeB64(p),
				}); err != nil {
					return
				}
			case "resize":
				// 尺寸只让当前持有输入锁的人改，免得观看者把 owner 的终端尺寸带偏
				if !holds.Load() {
					continue
				}
				if in.Cols > 0 && in.Rows > 0 {
					_ = b.Send(&protocol.Message{
						Type: protocol.TypeResize, CtxID: ctxID, Cols: in.Cols, Rows: in.Rows,
					})
				}
			}
		}
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-readDone:
			b.Log().Sys("Web 控制台断开")
			return
		case cm, ok := <-sub.Ctrl:
			if !ok {
				_ = send(wsOutput{Type: "bye", Text: s.byeText(b.ID)})
				return
			}
			// 输入权变化：被授权才可写，被收回立刻转只读
			switch cm.Type {
			case core.CtrlGranted:
				holds.Store(true)
			case core.CtrlRevoked:
				holds.Store(false)
			}
			if err := send(ctrlOutput(cm, ctxID, role, sub.OwnerName)); err != nil {
				return
			}
		case p, ok := <-sub.Out:
			if !ok {
				flushCtrl(sub, ctxID, role, sub.OwnerName, send) // 关通道前可能还压着一条控制消息
				_ = send(wsOutput{Type: "bye", Text: s.byeText(b.ID)})
				return
			}
			if err := send(wsOutput{Type: "output", CtxID: ctxID, Data: protocol.EncodeB64(p)}); err != nil {
				return
			}
		case <-ticker.C:
			ticks++
			if s.m.Get(b.ID) == nil {
				_ = send(wsOutput{Type: "bye", Text: "该机器已下线"})
				return
			}
			if ticks%recheckEvery != 0 {
				continue
			}
			cur := s.auth.RoleOf(id.SID)
			if cur == 0 {
				_ = send(wsOutput{Type: "bye", Text: "登录状态已失效，请重新登录"})
				return
			}
			// 机器等级也重新读取：管理员把门槛调高后，已打开的连接同样要断
			if cur < s.st.MinRoleOf(b.ID) {
				_ = send(wsOutput{Type: "bye", Text: "权限已变更，该连接被关闭"})
				return
			}
			// 授权被收回（或默认可看被关掉）后，已打开的观看连接也要立刻断
			if s.st.AccessModeFor(ctxID, id.UserID, cur) == store.ModeNone {
				_ = send(wsOutput{Type: "bye", Text: "该上下文的访问权限已被收回"})
				return
			}
		}
	}
}
