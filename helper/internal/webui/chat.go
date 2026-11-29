package webui

// chat.go：公共运维聊天室（单频道）。
//
// 形态类似微信群聊，但面向运维场景：
//   - 所有已登录账号都能发言，消息落 PostgreSQL，历史按 ID 向上翻页；
//   - WebSocket 只做实时推送（新消息 / 撤回 / 在线成员变化），不做业务请求，
//     发消息走 REST，好处是权限错误能拿到明确的 HTTP 状态码与提示；
//   - 告警（alert）：普通用户及以上可发，可指向一台机器，前端按卡片渲染；
//   - 公告（notice）：仅管理员，前端把最新一条置顶展示；
//   - 斜杠命令：/help /who /online /bots /ctx /alert /notice，
//     只查询的命令回复仅发给发起者（不落库），/alert 与 /notice 直接产出消息。
//
// 在线成员是内存态（连接集合按账号聚合），helper 重启即清空，不进库。

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"remoteassist-helper/internal/auth"
	"remoteassist-helper/internal/store"
	"remoteassist-helper/internal/webui/feat"
)

const (
	chatMaxBody   = 2000             // 单条消息最大字符数
	chatPageSize  = 50               // 历史默认条数
	chatPageMax   = 200              // 历史单页上限
	chatPingEvery = 30 * time.Second // 心跳间隔
	chatRecheck   = 30 * time.Second // 登录态复查间隔
)

// chatPeer 聊天室在线成员（同一账号多标签页只算一个人）
type chatPeer struct {
	UserID   int64  `json:"user_id"`
	Display  string `json:"display"`
	Username string `json:"username"`
	Role     int    `json:"role"`
	RoleName string `json:"role_name"`
	Conns    int    `json:"conns"`
}

// chatEvent 服务端 → 浏览器的实时事件
type chatEvent struct {
	Type    string             `json:"type"` // hello | message | deleted | presence
	Message *store.ChatMessage `json:"message,omitempty"`
	ID      int64              `json:"id,omitempty"`
	Users   []chatPeer         `json:"users,omitempty"`
	Notice  *store.ChatMessage `json:"notice,omitempty"`
}

// chatClient 一条浏览器连接
type chatClient struct {
	conn    *websocket.Conn
	wmu     sync.Mutex
	userID  int64
	display string
	uname   string
	role    int
}

// writeJSON 串行化写（广播与心跳可能同时发生）
func (c *chatClient) writeJSON(v any) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.conn.WriteJSON(v)
}

// ping 发一个 WebSocket ping 帧（浏览器自动回 pong）
func (c *chatClient) ping() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
}

// chatHub 在线连接集合
type chatHub struct {
	mu      sync.Mutex
	clients map[*chatClient]struct{}
}

func newChatHub() *chatHub {
	return &chatHub{clients: make(map[*chatClient]struct{})}
}

func (h *chatHub) add(c *chatClient) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	h.broadcastPresence()
}

func (h *chatHub) remove(c *chatClient) {
	h.mu.Lock()
	_, ok := h.clients[c]
	delete(h.clients, c)
	h.mu.Unlock()
	if ok {
		h.broadcastPresence()
	}
}

func (h *chatHub) snapshot() []*chatClient {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*chatClient, 0, len(h.clients))
	for c := range h.clients {
		out = append(out, c)
	}
	return out
}

// peers 在线成员（按角色降序、显示名升序）
func (h *chatHub) peers() []chatPeer {
	agg := make(map[int64]*chatPeer)
	for _, c := range h.snapshot() {
		p, ok := agg[c.userID]
		if !ok {
			p = &chatPeer{
				UserID: c.userID, Display: c.display, Username: c.uname,
				Role: c.role, RoleName: store.RoleName(c.role),
			}
			agg[c.userID] = p
		}
		p.Conns++
	}
	out := make([]chatPeer, 0, len(agg))
	for _, p := range agg {
		out = append(out, *p)
	}
	// 角色高的在前，同角色按显示名排序；稳定可预期，前端不用再排
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			a, b := out[i], out[j]
			if a.Role < b.Role || (a.Role == b.Role && a.Display > b.Display) {
				out[i], out[j] = b, a
			}
		}
	}
	return out
}

// broadcast 向所有在线连接推送一个事件
// broadcast 广播给所有在线连接。
// 写失败的连接说明对端已经走了：直接移出集合并关闭，
// 否则每次广播都要在一个死连接上等 10 秒写超时。
func (h *chatHub) broadcast(ev chatEvent) {
	var dead []*chatClient
	for _, c := range h.snapshot() {
		if err := c.writeJSON(ev); err != nil {
			dead = append(dead, c)
		}
	}
	for _, c := range dead {
		h.remove(c)
		_ = c.conn.Close()
	}
}

func (h *chatHub) broadcastPresence() {
	h.broadcast(chatEvent{Type: "presence", Users: h.peers()})
}

// Register 聊天室相关路由的挂载（由 webui.Register 调用）
func (s *Server) registerChat(mux *http.ServeMux) {
	s.chat = newChatHub()
	mux.Handle("GET /api/chat/messages", s.auth.RequireAuth(http.HandlerFunc(s.handleChatMessages)))
	mux.Handle("GET /api/chat/notice", s.auth.RequireAuth(http.HandlerFunc(s.handleChatNotice)))
	mux.Handle("POST /api/chat/send", s.auth.RequireAuth(http.HandlerFunc(s.handleChatSend)))
	mux.Handle("DELETE /api/chat/messages/{id}", s.auth.RequireAuth(http.HandlerFunc(s.handleChatDelete)))
	mux.Handle("/api/chat/ws", s.auth.RequireAuth(http.HandlerFunc(s.handleChatWS)))
}

// ---------- 历史与发送 ----------

// handleChatMessages GET /api/chat/messages?before=<id>&after=<id>&limit=50
// 返回按时间正序的一页消息：before 用于向上翻页（上一页最早那条 ID），
// after 用于断线重连后补齐期间漏掉的消息，两者互斥。
func (s *Server) handleChatMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var before, after int64
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "before 必须是正整数")
			return
		}
		before = n
	}
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "after 必须是正整数")
			return
		}
		after = n
	}
	if before > 0 && after > 0 {
		writeError(w, http.StatusBadRequest, "before 与 after 不能同时使用")
		return
	}
	limit := chatPageSize
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "limit 必须是正整数")
			return
		}
		limit = n
	}
	if limit > chatPageMax {
		limit = chatPageMax
	}
	// 搜索模式：只按关键字查历史，与 before/after 互斥
	if kw := strings.TrimSpace(q.Get("q")); kw != "" {
		if before > 0 || after > 0 {
			writeError(w, http.StatusBadRequest, "搜索时不能同时使用 before/after")
			return
		}
		if utf8.RuneCountInString(kw) > 64 {
			writeError(w, http.StatusBadRequest, "搜索关键字过长")
			return
		}
		list, err := s.st.SearchChat(kw, limit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "搜索消息失败: "+err.Error())
			return
		}
		writeJSON(w, map[string]any{"messages": list, "query": kw})
		return
	}
	var (
		list []store.ChatMessage
		err  error
	)
	if after > 0 {
		list, err = s.st.ListChatAfter(after, limit)
	} else {
		list, err = s.st.ListChat(before, limit)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取消息失败: "+err.Error())
		return
	}
	resp := map[string]any{"messages": list}
	// 首屏（既非翻页也非补齐）顺带返回最新公告，省掉一次独立请求
	if before == 0 && after == 0 {
		notice, nerr := s.st.LatestNotice()
		switch {
		case nerr == nil:
			resp["notice"] = notice
		case errors.Is(nerr, store.ErrNotFound):
			resp["notice"] = nil
		default:
			s.prog.Error("读取最新公告失败: %v", nerr)
		}
	}
	writeJSON(w, resp)
}

// handleChatNotice GET /api/chat/notice
// 最新公告（没有则 notice 为 null）。前端撤回公告后据此回退到上一条。
func (s *Server) handleChatNotice(w http.ResponseWriter, r *http.Request) {
	notice, err := s.st.LatestNotice()
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "读取公告失败: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"notice": notice})
}

// chatSendIn 发消息请求体
type chatSendIn struct {
	Kind  string `json:"kind"`   // text | alert | notice
	Text  string `json:"text"`   // 正文；以 / 开头时按命令解析
	BotID string `json:"bot_id"` // alert 可指向的机器
}

// handleChatSend POST /api/chat/send
//
// 成功时返回 {"messages":[...]}：正常情况下是刚发出的那一条；
// 执行斜杠命令时是只回给发起者的系统消息（id=0，不落库）。
func (s *Server) handleChatSend(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	var in chatSendIn
	if !decodeBody(w, r, &in) {
		return
	}
	text := strings.TrimSpace(in.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "消息不能为空")
		return
	}
	if utf8.RuneCountInString(text) > chatMaxBody {
		writeError(w, http.StatusBadRequest, "消息过长（最多 2000 字）")
		return
	}

	// 斜杠命令：只回给发起者，不落库（/alert、/notice 例外，它们产出真正的消息）
	if strings.HasPrefix(text, "/") {
		replies, err := s.chatCommand(id, r, text)
		if err != nil {
			writeChatErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"messages": replies})
		return
	}

	kind := in.Kind
	if kind == "" {
		kind = store.ChatText
	}
	if !store.ValidChatKind(kind) {
		writeError(w, http.StatusBadRequest, "未知的消息类型")
		return
	}
	msg, err := s.postChat(id, r, kind, text, strings.TrimSpace(in.BotID))
	if err != nil {
		writeChatErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"messages": []*store.ChatMessage{msg}})
}

// chatDenied 「有权限但权限不够」：映射 403，与内部错误（500）区分开。
type chatDenied struct{ msg string }

func (e chatDenied) Error() string { return e.msg }

// chatInvalid 命令参数/用法错误：映射 400，提示用户改用法而不是报「服务器错误」。
type chatInvalid struct{ msg string }

func (e chatInvalid) Error() string { return e.msg }

// writeChatErr 按错误类型映射状态码：403 权限不足、400 用法错误，其余 500。
func writeChatErr(w http.ResponseWriter, err error) {
	var (
		denied  chatDenied
		invalid chatInvalid
	)
	switch {
	case errors.As(err, &denied):
		writeError(w, http.StatusForbidden, denied.Error())
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, invalid.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// postChat 校验权限后落库并广播一条消息
func (s *Server) postChat(id *auth.Identity, r *http.Request, kind, body, botID string) (*store.ChatMessage, error) {
	switch kind {
	case store.ChatAlert:
		if !id.CanOperate() {
			return nil, chatDenied{"观察者不能发布告警"}
		}
	case store.ChatNotice:
		if id.Role < store.RoleAdmin {
			return nil, chatDenied{"只有管理员可以发布公告"}
		}
	}
	if botID != "" {
		// 告警指向的机器必须是自己能看到的，避免借告警泄露机器存在性
		if id.Role < s.st.MinRoleOf(botID) {
			return nil, chatDenied{"无权对该机器发布告警"}
		}
	}
	display := id.DisplayName
	if display == "" {
		display = id.Username
	}
	msg, err := s.st.AppendChat(store.ChatMessage{
		Kind:        kind,
		UserID:      id.UserID,
		Username:    id.Username,
		DisplayName: display,
		Role:        id.Role,
		Body:        body,
		BotID:       botID,
	})
	if err != nil {
		return nil, errors.New("保存消息失败: " + err.Error())
	}
	s.chat.broadcast(chatEvent{Type: "message", Message: msg})

	// 告警与公告属于运维动作，写审计（普通发言不入审计，避免刷屏）
	action := ""
	switch kind {
	case store.ChatAlert:
		action = store.ActionChatAlert
	case store.ChatNotice:
		action = store.ActionChatNotice
	}
	if action != "" {
		target := botID
		if target == "" {
			target = "聊天室"
		}
		if err := s.st.Audit(store.AuditEntry{
			UserID: id.UserID, Username: id.Username, Action: action,
			Target: target, Detail: body, IP: auth.ClientIP(r),
		}); err != nil {
			s.prog.Error("写聊天室审计失败: %v", err)
		}
	}
	return msg, nil
}

// handleChatDelete DELETE /api/chat/messages/{id}
// 本人可撤回自己的消息，管理员可撤回任意消息。
func (s *Server) handleChatDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	msgID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || msgID <= 0 {
		writeError(w, http.StatusBadRequest, "消息 ID 非法")
		return
	}
	m, err := s.st.ChatByID(msgID)
	if err != nil {
		writeError(w, http.StatusNotFound, "消息不存在")
		return
	}
	if m.UserID != id.UserID && id.Role < store.RoleAdmin {
		writeError(w, http.StatusForbidden, "只能撤回自己的消息")
		return
	}
	if _, err := s.st.DeleteChat(msgID); err != nil {
		writeError(w, http.StatusInternalServerError, "撤回失败: "+err.Error())
		return
	}
	s.chat.broadcast(chatEvent{Type: "deleted", ID: msgID})

	// 微信式留痕：撤回后补一条居中的系统消息，刷新历史也能看到
	actor := id.DisplayName
	if actor == "" {
		actor = id.Username
	}
	sys, err := s.st.AppendChat(store.ChatMessage{
		Kind: "system", Body: actor + " 撤回了一条消息",
	})
	if err == nil {
		s.chat.broadcast(chatEvent{Type: "message", Message: sys})
	}
	writeJSON(w, map[string]any{"status": "ok", "message": sys})
}

// ---------- 斜杠命令 ----------

// chatCommand 执行一条斜杠命令，返回只给发起者看的系统消息。
// 需要广播的消息（/alert、/notice）由 postChat 直接发出，这里只返回确认语。
func (s *Server) chatCommand(id *auth.Identity, r *http.Request, line string) ([]store.ChatMessage, error) {
	name, rest := splitCommand(line)
	sys := func(body string) []store.ChatMessage {
		return []store.ChatMessage{{
			Kind: "system", DisplayName: "系统", Body: body, At: time.Now(),
		}}
	}

	switch name {
	case "help":
		return sys("可用命令：\n" +
			"/help 显示本帮助\n" +
			"/who 聊天室在线成员\n" +
			"/online 当前在线的机器\n" +
			"/bots 机器与上下文概况\n" +
			"/ctx 我的操作上下文\n" +
			"/alert [@机器ID] 内容 发布告警（普通用户及以上）\n" +
			"/notice 内容 发布公告（管理员）"), nil

	case "who":
		peers := s.chat.peers()
		if len(peers) == 0 {
			return sys("聊天室当前没有其他在线成员"), nil
		}
		parts := make([]string, 0, len(peers))
		for _, p := range peers {
			parts = append(parts, p.Display+"（"+p.RoleName+"）")
		}
		return sys("在线 " + strconv.Itoa(len(peers)) + " 人：" + strings.Join(parts, "、")), nil

	case "online":
		minRoles, err := s.st.MinRoles()
		if err != nil {
			return nil, errors.New("读取机器等级失败: " + err.Error())
		}
		var parts []string
		for _, b := range s.m.BotInfos() {
			min, ok := minRoles[b.ID]
			if !ok {
				min = store.DefaultBotMinRole
			}
			if id.Role < min {
				continue
			}
			name := b.Name
			if name == "" {
				name = b.ID
			}
			if b.Buffered {
				name += "（弱网）"
			}
			parts = append(parts, name+"["+b.ID+"]")
		}
		if len(parts) == 0 {
			return sys("当前没有在线机器"), nil
		}
		return sys("在线机器 " + strconv.Itoa(len(parts)) + " 台：" + strings.Join(parts, "、")), nil

	case "bots":
		minRoles, err := s.st.MinRoles()
		if err != nil {
			return nil, errors.New("读取机器等级失败: " + err.Error())
		}
		online, buffered, ctxs := 0, 0, 0
		for _, b := range s.m.BotInfos() {
			min, ok := minRoles[b.ID]
			if !ok {
				min = store.DefaultBotMinRole
			}
			if id.Role < min {
				continue
			}
			online++
			if b.Buffered {
				buffered++
			}
			ctxs += b.CtxCount
		}
		return sys("机器概况：在线 " + strconv.Itoa(online) + " 台（弱网 " +
			strconv.Itoa(buffered) + "）· 活跃上下文 " + strconv.Itoa(ctxs) + " 条"), nil

	case "ctx":
		list, err := s.st.ListMyContexts(id.UserID)
		if err != nil {
			return nil, errors.New("读取上下文失败: " + err.Error())
		}
		if len(list) == 0 {
			return sys("你还没有自己的操作上下文"), nil
		}
		var parts []string
		for i, c := range list {
			if i >= 8 {
				parts = append(parts, "…共 "+strconv.Itoa(len(list))+" 条")
				break
			}
			state := "离线"
			if b := s.m.Get(c.BotID); b != nil {
				state = "在线"
			}
			if c.Cwd != "" {
				state += " · " + c.Cwd
			}
			parts = append(parts, c.BotID+" "+state)
		}
		return sys(strings.Join(parts, "\n")), nil

	case "alert":
		if !id.CanOperate() {
			return nil, chatDenied{"观察者不能发布告警"}
		}
		body, botID := parseAlertArgs(rest)
		if body == "" {
			return nil, chatInvalid{"用法：/alert [@机器ID] 内容"}
		}
		msg, err := s.postChat(id, r, store.ChatAlert, body, botID)
		if err != nil {
			return nil, err
		}
		return sys("告警已发布（#" + strconv.FormatInt(msg.ID, 10) + "）"), nil

	case "notice":
		if id.Role < store.RoleAdmin {
			return nil, chatDenied{"只有管理员可以发布公告"}
		}
		body := strings.TrimSpace(rest)
		if body == "" {
			return nil, chatInvalid{"用法：/notice 内容"}
		}
		msg, err := s.postChat(id, r, store.ChatNotice, body, "")
		if err != nil {
			return nil, err
		}
		return sys("公告已发布（#" + strconv.FormatInt(msg.ID, 10) + "）"), nil

	default:
		return sys("未知命令：" + name + "，输入 /help 查看可用命令"), nil
	}
}

// splitCommand 拆出命令名（不含 /）与剩余参数
func splitCommand(line string) (string, string) {
	line = strings.TrimPrefix(strings.TrimSpace(line), "/")
	i := strings.IndexAny(line, " \t")
	if i < 0 {
		return strings.ToLower(line), ""
	}
	return strings.ToLower(line[:i]), strings.TrimSpace(line[i+1:])
}

// parseAlertArgs 解析 /alert 的参数：可选前缀 @botID，其余是告警正文
func parseAlertArgs(rest string) (body, botID string) {
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "@") {
		return rest, ""
	}
	i := strings.IndexAny(rest, " \t")
	if i < 0 {
		return "", strings.TrimPrefix(rest, "@")
	}
	return strings.TrimSpace(rest[i+1:]), strings.TrimPrefix(rest[:i], "@")
}

// ---------- 实时通道 ----------

// handleChatWS GET /api/chat/ws
// 只推送不接收业务请求：浏览器发来的任何文本都忽略，读到错误即断开。
func (s *Server) handleChatWS(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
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

	display := id.DisplayName
	if display == "" {
		display = id.Username
	}
	c := &chatClient{
		conn: conn, userID: id.UserID, display: display,
		uname: id.Username, role: id.Role,
	}
	s.chat.add(c)
	defer s.chat.remove(c)

	// hello 带上当前在线名单与最新公告，前端一次拿齐，不必再请求一次
	hello := chatEvent{Type: "hello", Users: s.chat.peers()}
	if notice, err := s.st.LatestNotice(); err == nil {
		hello.Notice = notice
	}
	if err := c.writeJSON(hello); err != nil {
		return
	}

	done := make(chan struct{})
	defer close(done)

	// 心跳：WebSocket ping 帧 + 登录态复查
	go func() {
		ticker := time.NewTicker(chatPingEvery)
		defer ticker.Stop()
		recheck := time.NewTicker(chatRecheck)
		defer recheck.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := c.ping(); err != nil {
					return
				}
			case <-recheck.C:
				// 会话被撤销 / 账号被停用：立即断开，避免继续收到聊天内容
				if s.auth.RoleOf(id.SID) == 0 {
					_ = c.writeJSON(chatEvent{Type: "bye"})
					_ = conn.Close()
					return
				}
			}
		}
	}()

	_ = conn.SetReadDeadline(time.Now().Add(chatPingEvery * 3))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(chatPingEvery * 3))
	})
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}
