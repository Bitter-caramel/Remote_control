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
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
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

	chatSendQueue = 64 // 单个连接的待发队列长度；排满即判定为慢客户端并断开

	chatFileMax     = 50 << 20 // 单个文件上限（50MB）
	chatFileBodyMax = chatFileMax + (1 << 20)
	chatFileNameMax = 120 // 文件名最大字符数
	chatFileIDLen   = 32  // 16 字节随机数的 hex 长度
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

// chatClient 一条浏览器连接。
//
// 所有数据帧都由独立的 writeLoop 负责写：广播只往 send 队列里塞一条事件，
// 这样某个标签页卡住（弱网、断网没断开）时，最多填满它自己的队列，
// 不会让所有人的发言、上传请求都跟着等 10 秒写超时。
type chatClient struct {
	conn    *websocket.Conn
	send    chan chatEvent
	closeMu sync.Mutex // 保护 closed：保证 close 与 enqueue 不会交叉到已关闭的 channel
	closed  bool
	userID  int64
	display string
	uname   string
	role    int
}

// writeLoop 串行写出该连接的所有事件与心跳；连接不可用即退出。
func (c *chatClient) writeLoop() {
	defer c.conn.Close()
	ticker := time.NewTicker(chatPingEvery)
	defer ticker.Stop()
	for {
		select {
		case ev, ok := <-c.send:
			if !ok {
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteJSON(ev); err != nil {
				return
			}
		case <-ticker.C:
			// WriteControl 可以与数据帧并发调用，这里不需要额外加锁
			if err := c.conn.WriteControl(websocket.PingMessage, nil,
				time.Now().Add(5*time.Second)); err != nil {
				return
			}
		}
	}
}

// enqueue 非阻塞投递一条事件；队列满说明对端已经跟不上，直接关掉它。
func (c *chatClient) enqueue(ev chatEvent) bool {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return false
	}
	select {
	case c.send <- ev:
		c.closeMu.Unlock()
		return true
	default:
		c.closeMu.Unlock()
		c.close(0, "") // 先释放锁再关闭，避免 close 里重复取同一把锁
		return false
	}
}

// close 关闭连接（可重复调用）。code=4001 表示登录态失效，前端收到后直接回登录页；
// code=0 只关连接，不发关闭帧（对端已经不可写时不发更省事）。
func (c *chatClient) close(code int, reason string) {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	c.closed = true
	close(c.send)
	c.closeMu.Unlock()

	if code != 0 {
		// 最多等 1 秒，避免在广播路径上被写超时拖住
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	}
	_ = c.conn.Close()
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
		c.close(0, "")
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
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role != out[j].Role {
			return out[i].Role > out[j].Role
		}
		return out[i].Display < out[j].Display
	})
	return out
}

// broadcast 向所有在线连接投递一个事件。
// 只写各自的内存队列，不在这里等网络；跟不上队列的连接会被 enqueue 关掉。
func (h *chatHub) broadcast(ev chatEvent) {
	for _, c := range h.snapshot() {
		c.enqueue(ev)
	}
}

func (h *chatHub) broadcastPresence() {
	h.broadcast(chatEvent{Type: "presence", Users: h.peers()})
}

// Register 聊天室相关路由的挂载（由 webui.Register 调用）
func (s *Server) registerChat(mux *http.ServeMux) {
	s.chat = newChatHub()
	// 发言：每秒补 2 个令牌、最多攒 10 个；上传：每 5 秒补 1 个、最多攒 3 个。
	// 只为挡住脚本刷屏与反复上传大文件，正常鼠标操作远达不到这个量。
	s.sendLimit = newRateLimiter(2, 10)
	s.uploadLimit = newRateLimiter(0.2, 3)
	mux.Handle("GET /api/chat/messages", s.auth.RequireAuth(http.HandlerFunc(s.handleChatMessages)))
	mux.Handle("GET /api/chat/notice", s.auth.RequireAuth(http.HandlerFunc(s.handleChatNotice)))
	mux.Handle("POST /api/chat/send", s.auth.RequireAuth(http.HandlerFunc(s.handleChatSend)))
	mux.Handle("POST /api/chat/upload", s.auth.RequireAuth(http.HandlerFunc(s.handleChatUpload)))
	mux.Handle("GET /api/chat/files/{id}", s.auth.RequireAuth(http.HandlerFunc(s.handleChatFile)))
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
	if !s.sendLimit.allow(strconv.FormatInt(id.UserID, 10)) {
		writeError(w, http.StatusTooManyRequests, "发言太快了，请稍后再试")
		return
	}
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

// ---------- 文件 ----------

// 允许在浏览器里直接预览的类型：只列位图。
// SVG/HTML 一律当下载，避免同源脚本被当成页面执行；PDF、Office 文档也只下载。
var chatImageTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
	"image/bmp":  true,
}

// newChatFileID 生成文件 ID（16 字节随机 hex，不可猜测，也直接用作磁盘文件名）
func newChatFileID() (string, error) {
	buf := make([]byte, chatFileIDLen/2)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// validChatFileID 校验文件 ID：只允许小写 hex，天然挡住路径穿越。
func validChatFileID(s string) bool {
	if len(s) != chatFileIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// cleanChatFileName 只保留文件名本身：去掉路径部分与控制字符，并限制长度。
func cleanChatFileName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name))
	if name == "." || name == ".." {
		return ""
	}
	if runes := []rune(name); len(runes) > chatFileNameMax {
		name = string(runes[:chatFileNameMax])
	}
	return name
}

// sniffChatFileMime 读取文件头判断真实类型（不信任浏览器报的 Content-Type）。
func sniffChatFileMime(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	return http.DetectContentType(head[:n]), nil
}

// handleChatUpload POST /api/chat/upload（multipart/form-data，字段名 file）
//
// 文件流式落到 <filesDir>/<fileID>，再写一条 kind=file 的消息并广播；
// 聊天框里只显示文件卡片或图片缩略图，点开才取文件内容。
func (s *Server) handleChatUpload(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	if !s.uploadLimit.allow(strconv.FormatInt(id.UserID, 10)) {
		writeError(w, http.StatusTooManyRequests, "上传太频繁，请稍后再试")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, chatFileBodyMax)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "请用 multipart/form-data 上传文件")
		return
	}
	part, err := chatFilePart(mr)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer part.Close()

	name := cleanChatFileName(part.FileName())
	if name == "" {
		writeError(w, http.StatusBadRequest, "缺少文件名")
		return
	}
	if err := os.MkdirAll(s.filesDir, 0o700); err != nil {
		writeError(w, http.StatusInternalServerError, "创建文件目录失败: "+err.Error())
		return
	}
	fileID, err := newChatFileID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "生成文件 ID 失败: "+err.Error())
		return
	}
	final := filepath.Join(s.filesDir, fileID)
	tmp := final + ".part"

	f, err := os.Create(tmp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存文件失败: "+err.Error())
		return
	}
	size, cerr := io.Copy(f, part)
	if err := f.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
		_ = os.Remove(tmp)
		var tooBig *http.MaxBytesError
		if errors.As(cerr, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "文件过大（最大 50MB）")
			return
		}
		writeError(w, http.StatusBadRequest, "读取上传内容失败: "+cerr.Error())
		return
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, "保存文件失败: "+err.Error())
		return
	}
	// 配额：files 目录是聊天室专用空间，写完才拿到真实大小（multipart 头不可信），
	// 超限就把刚写的文件删掉，不留下「占着空间却发不出去」的残骸。
	if s.overQuota(size) {
		_ = os.Remove(final)
		writeError(w, http.StatusInsufficientStorage,
			"聊天室文件空间已满（上限 "+formatFileSize(chatFilesQuota())+
				"），可等待历史自动清理，或由管理员调整 RA_CHAT_FILES_MB")
		return
	}
	mimeType, err := sniffChatFileMime(final)
	if err != nil {
		_ = os.Remove(final)
		writeError(w, http.StatusInternalServerError, "识别文件类型失败: "+err.Error())
		return
	}

	display := id.DisplayName
	if display == "" {
		display = id.Username
	}
	msg, err := s.st.AppendChat(store.ChatMessage{
		Kind: store.ChatFile, UserID: id.UserID, Username: id.Username,
		DisplayName: display, Role: id.Role, Body: name,
		FileID: fileID, FileName: name, FileSize: size, FileMime: mimeType,
	})
	if err != nil {
		_ = os.Remove(final)
		writeError(w, http.StatusInternalServerError, "保存消息失败: "+err.Error())
		return
	}
	s.chat.broadcast(chatEvent{Type: "message", Message: msg})
	if err := s.st.Audit(store.AuditEntry{
		UserID: id.UserID, Username: id.Username, Action: store.ActionChatFile,
		Target: "聊天室", Detail: name + "（" + formatFileSize(size) + "）",
		IP: auth.ClientIP(r),
	}); err != nil {
		s.prog.Error("写聊天室文件审计失败: %v", err)
	}
	writeJSON(w, map[string]any{"messages": []*store.ChatMessage{msg}})
}

// chatFilePart 从 multipart 流里找到字段名为 file 的第一段
func chatFilePart(mr *multipart.Reader) (*multipart.Part, error) {
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("没有收到文件")
		}
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				return nil, errors.New("文件过大（最大 50MB）")
			}
			return nil, errors.New("解析上传内容失败: " + err.Error())
		}
		if p.FormName() == "file" {
			return p, nil
		}
		_ = p.Close()
	}
}

// ChatThumbSuffix 缩略图缓存文件后缀（原图同目录，文件名 = file_id + 后缀）
const ChatThumbSuffix = ".thumb.jpg"

const (
	chatThumbMax    = 360         // 缩略图最长边像素
	chatThumbSrcMax = 20 << 20    // 超过 20MB 的原图不缩，直接给原图
	chatThumbPixels = 8000 * 8000 // 解码前先看尺寸，挡住解压炸弹
)

// chatThumbable 只有 jpeg / png / gif 能用标准库解码，其它图片回落到原图。
func chatThumbable(mimeType string) bool {
	switch mimeType {
	case "image/jpeg", "image/png", "image/gif":
		return true
	}
	return false
}

// serveChatThumb 返回聊天列表用的小图：首次访问生成并缓存到磁盘，之后直接读缓存。
// 手机照片动辄十几 MB，列表里直接加载原图会拖慢整屏；缩略图最长边 360px 足够。
func (s *Server) serveChatThumb(w http.ResponseWriter, r *http.Request, m *store.ChatMessage) {
	cachePath := filepath.Join(s.filesDir, m.FileID+ChatThumbSuffix)
	if data, err := os.ReadFile(cachePath); err == nil {
		writeChatThumb(w, r, m, data)
		return
	}

	src, err := os.Open(filepath.Join(s.filesDir, m.FileID))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "文件已被清理")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取文件失败: "+err.Error())
		return
	}
	defer src.Close()

	// 太大或尺寸离谱就别费劲解码了，让浏览器直接拿原图
	info, err := src.Stat()
	if err != nil || info.Size() > chatThumbSrcMax {
		http.Redirect(w, r, "/api/chat/files/"+m.FileID, http.StatusTemporaryRedirect)
		return
	}
	cfg, _, err := image.DecodeConfig(src)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > chatThumbPixels {
		http.Redirect(w, r, "/api/chat/files/"+m.FileID, http.StatusTemporaryRedirect)
		return
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		http.Redirect(w, r, "/api/chat/files/"+m.FileID, http.StatusTemporaryRedirect)
		return
	}
	img, _, err := image.Decode(src)
	if err != nil {
		http.Redirect(w, r, "/api/chat/files/"+m.FileID, http.StatusTemporaryRedirect)
		return
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, fitImage(img, chatThumbMax), &jpeg.Options{Quality: 82}); err != nil {
		http.Redirect(w, r, "/api/chat/files/"+m.FileID, http.StatusTemporaryRedirect)
		return
	}
	// 写缓存失败不影响本次返回（比如目录只读），下次再生成
	_ = os.WriteFile(cachePath, buf.Bytes(), 0o644)
	writeChatThumb(w, r, m, buf.Bytes())
}

// writeChatThumb 缩略图与文件 ID 一一对应，可以长期缓存
func writeChatThumb(w http.ResponseWriter, r *http.Request, m *store.ChatMessage, data []byte) {
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("ETag", `"`+m.FileID+`-t"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

// fitImage 用区域平均把图缩到最长边不超过 max。
// 聊天缩略图只需要「看得清大概」，一像素取一小块的平均色就够，不引第三方图像库。
func fitImage(src image.Image, maxSide int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return src
	}
	scale := float64(maxSide) / float64(max(sw, sh))
	if scale >= 1 {
		return src
	}
	dw, dh := max(1, int(float64(sw)*scale)), max(1, int(float64(sh)*scale))
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy0 := b.Min.Y + y*sh/dh
		sy1 := b.Min.Y + (y+1)*sh/dh
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		for x := 0; x < dw; x++ {
			sx0 := b.Min.X + x*sw/dw
			sx1 := b.Min.X + (x+1)*sw/dw
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			var r, g, bl, a, n uint64
			for yy := sy0; yy < sy1; yy++ {
				for xx := sx0; xx < sx1; xx++ {
					cr, cg, cb, ca := src.At(xx, yy).RGBA()
					r += uint64(cr)
					g += uint64(cg)
					bl += uint64(cb)
					a += uint64(ca)
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(r / n >> 8), G: uint8(g / n >> 8),
				B: uint8(bl / n >> 8), A: uint8(a / n >> 8),
			})
		}
	}
	return dst
}

// handleChatFile GET /api/chat/files/{id}[?thumb=1]
//
// 图片（png/jpeg/gif/webp/bmp）内联展示，并带一年期的私有缓存：
// 文件 ID 不可变，刷新页面后浏览器直接命中缓存，不再回源。
// 带 ?thumb=1 且能解码时返回最长边 360px 的缩略图（聊天列表用），打不开就 307 回原图。
// 其它类型一律 application/octet-stream + attachment，只能下载后本地查看。
func (s *Server) handleChatFile(w http.ResponseWriter, r *http.Request) {
	fileID := r.PathValue("id")
	if !validChatFileID(fileID) {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	m, err := s.st.ChatFileByID(fileID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "文件不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取文件信息失败: "+err.Error())
		return
	}
	if r.URL.Query().Get("thumb") != "" && chatThumbable(m.FileMime) {
		s.serveChatThumb(w, r, m)
		return
	}
	f, err := os.Open(filepath.Join(s.filesDir, fileID))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "文件已被清理")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取文件失败: "+err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取文件失败: "+err.Error())
		return
	}

	h := w.Header()
	if chatImageTypes[m.FileMime] {
		h.Set("Content-Type", m.FileMime)
		h.Set("Content-Disposition", mime.FormatMediaType("inline",
			map[string]string{"filename": m.FileName}))
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
		h.Set("ETag", `"`+fileID+`"`)
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment",
			map[string]string{"filename": m.FileName}))
		h.Set("Cache-Control", "private, no-store")
	}
	http.ServeContent(w, r, m.FileName, info.ModTime(), f)
}

// formatFileSize 字节数转人类可读文本（审计日志用，与前端卡片风格一致）
func formatFileSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n)
	i := -1
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + " " + units[i]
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
	// 文件消息：撤回时顺手删掉磁盘上的文件（含缩略图缓存），不必等保留策略兜底
	if m.FileID != "" {
		for _, name := range []string{m.FileID, m.FileID + ChatThumbSuffix} {
			if err := os.Remove(filepath.Join(s.filesDir, name)); err != nil &&
				!errors.Is(err, os.ErrNotExist) {
				s.prog.Error("删除聊天文件失败: %v", err)
			}
		}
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

	display := id.DisplayName
	if display == "" {
		display = id.Username
	}
	c := &chatClient{
		conn: conn, send: make(chan chatEvent, chatSendQueue),
		userID: id.UserID, display: display, uname: id.Username, role: id.Role,
	}

	/* 会话失效（改口令 / 被踢下线 / 过期）后这条长连接也要断；
	   4001 是与前端的约定：收到就弹回登录页，而不是继续重连。 */
	stopWatch := feat.WatchSession(func() bool { return s.auth.Valid(id.SID) }, func() {
		c.close(4001, "登录状态已失效")
	})
	defer stopWatch()

	s.chat.add(c)
	defer s.chat.remove(c)

	go c.writeLoop()

	// hello 带上当前在线名单与最新公告，前端一次拿齐，不必再请求一次
	hello := chatEvent{Type: "hello", Users: s.chat.peers()}
	if notice, err := s.st.LatestNotice(); err == nil {
		hello.Notice = notice
	}
	c.enqueue(hello)

	// 读循环只负责发现对端断开：浏览器不上行业务消息，心跳由 writeLoop 发 ping 帧。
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
