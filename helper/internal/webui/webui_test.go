package webui

// webui_test.go：控制台的 HTTP 级回归测试。
//
// 覆盖的是「门禁与安全边界」这类改前端碰不到、改后端容易碰坏的行为：
// 未登录拦截、角色权限、撤回权限、登录失败限速、安全响应头。
//
// 与其它数据库用例一样依赖 RA_TEST_PG_DSN；未设置时整组跳过。
// 共用同一个测试库，必须 -p 1 串行跑。

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"remoteassist-helper/internal/auth"
	"remoteassist-helper/internal/core"
	"remoteassist-helper/internal/store"
	"remoteassist-helper/logx"
)

const testPassword = "test-pass-123"

type testEnv struct {
	base  string
	st    *store.Store
	files string // 聊天室文件目录
}

// newTestEnv 起一套真实的 webui 路由（httptest），并清空测试库
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dsn := os.Getenv("RA_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("未设置 RA_TEST_PG_DSN，跳过数据库测试")
	}

	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("连接测试数据库失败: %v", err)
	}
	if _, err := raw.Exec(`TRUNCATE users, bots, sessions, audit_log, contexts,
		context_grants, context_requests, context_segments, replay_settings,
		user_prefs, chat_messages RESTART IDENTITY CASCADE`); err != nil {
		raw.Close()
		t.Fatalf("清空测试数据失败: %v", err)
	}
	raw.Close()

	st, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	dir := t.TempDir()
	prog, err := logx.NewProgramLog(dir)
	if err != nil {
		t.Fatalf("初始化日志失败: %v", err)
	}
	t.Cleanup(func() { prog.Close() })

	m := core.NewManager(dir, prog, logx.NewBotsLog(dir))
	a := auth.New(st, []byte("test-signing-key-0123456789abcdef"), time.Hour)

	mux := http.NewServeMux()
	files := t.TempDir()
	Register(mux, m, prog, st, a, files)
	ts := httptest.NewServer(SecurityHeaders(mux))
	t.Cleanup(ts.Close)
	return &testEnv{base: ts.URL, st: st, files: files}
}

// createUser 直接建账号（绕过 HTTP），迭代次数调小让测试跑得快
func (e *testEnv) createUser(t *testing.T, username, password string, role int) *store.User {
	t.Helper()
	salt, err := auth.NewSalt()
	if err != nil {
		t.Fatalf("生成盐失败: %v", err)
	}
	hash, err := auth.Derive(password, salt, 1000)
	if err != nil {
		t.Fatalf("派生口令失败: %v", err)
	}
	u, err := e.st.CreateUser(username, "", hash, salt, 1000, role)
	if err != nil {
		t.Fatalf("创建账号 %s 失败: %v", username, err)
	}
	return u
}

func (e *testEnv) client(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("创建 Cookie 容器失败: %v", err)
	}
	return &http.Client{Jar: jar, Timeout: 15 * time.Second}
}

// do 发一个请求并返回状态码与响应体
func do(t *testing.T, c *http.Client, method, url, body string) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s 失败: %v", method, url, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败: %v", err)
	}
	return resp.StatusCode, out
}

// login 用账号口令登录，返回状态码
func (e *testEnv) login(t *testing.T, c *http.Client, username, password string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	code, _ := do(t, c, "POST", e.base+"/api/login", string(body))
	return code
}

func (e *testEnv) loginOK(t *testing.T, username string) *http.Client {
	t.Helper()
	c := e.client(t)
	if code := e.login(t, c, username, testPassword); code != http.StatusOK {
		t.Fatalf("登录 %s 失败，状态码 %d", username, code)
	}
	return c
}

// TestRequireAuth 未登录一律 401，且返回 JSON 而不是跳转
func TestRequireAuth(t *testing.T) {
	e := newTestEnv(t)
	c := e.client(t)
	code, body := do(t, c, "GET", e.base+"/api/me", "")
	if code != http.StatusUnauthorized {
		t.Fatalf("未登录访问 /api/me 期望 401，实际 %d", code)
	}
	var out map[string]string
	if err := json.Unmarshal(body, &out); err != nil || out["error"] == "" {
		t.Fatalf("401 响应应为带 error 的 JSON，实际 %s", body)
	}
}

// TestRoleGates 角色门禁：观察者只读、普通用户不能管账号、管理员可以
func TestRoleGates(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "admin", testPassword, store.RoleAdmin)
	e.createUser(t, "operator", testPassword, store.RoleOperator)
	e.createUser(t, "viewer", testPassword, store.RoleObserver)

	viewer := e.loginOK(t, "viewer")
	if code, _ := do(t, viewer, "GET", e.base+"/api/me", ""); code != http.StatusOK {
		t.Fatalf("观察者读 /api/me 期望 200，实际 %d", code)
	}
	if code, _ := do(t, viewer, "GET", e.base+"/api/users", ""); code != http.StatusForbidden {
		t.Fatalf("观察者读 /api/users 期望 403，实际 %d", code)
	}
	if code, _ := do(t, viewer, "POST", e.base+"/api/chat/send",
		`{"kind":"alert","text":"观察者不该能发告警"}`); code != http.StatusForbidden {
		t.Fatalf("观察者发告警期望 403，实际 %d", code)
	}

	operator := e.loginOK(t, "operator")
	if code, _ := do(t, operator, "GET", e.base+"/api/users", ""); code != http.StatusForbidden {
		t.Fatalf("普通用户读 /api/users 期望 403，实际 %d", code)
	}

	admin := e.loginOK(t, "admin")
	if code, _ := do(t, admin, "GET", e.base+"/api/users", ""); code != http.StatusOK {
		t.Fatalf("管理员读 /api/users 期望 200，实际 %d", code)
	}
}

// TestAuditList 审计日志只对管理员开放，且返回最近的登录记录
func TestAuditList(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "admin", testPassword, store.RoleAdmin)
	e.createUser(t, "operator", testPassword, store.RoleOperator)

	admin := e.loginOK(t, "admin")
	operator := e.loginOK(t, "operator")

	if code, _ := do(t, operator, "GET", e.base+"/api/audit", ""); code != http.StatusForbidden {
		t.Fatalf("普通用户读审计期望 403，实际 %d", code)
	}
	code, body := do(t, admin, "GET", e.base+"/api/audit?limit=10", "")
	if code != http.StatusOK {
		t.Fatalf("管理员读审计期望 200，实际 %d", code)
	}
	var out struct {
		Entries []store.AuditEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Entries) == 0 {
		t.Fatalf("审计列表应为非空 JSON，实际 %s", body)
	}
	if out.Entries[0].Action != store.ActionLogin {
		t.Fatalf("最新一条应为登录记录，实际 %s", out.Entries[0].Action)
	}
}

// TestMustChangePassword 被管理员重置口令后，只放行看身份与改口令，改完才恢复
func TestMustChangePassword(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "admin", testPassword, store.RoleAdmin)
	target := e.createUser(t, "operator", testPassword, store.RoleOperator)

	admin := e.loginOK(t, "admin")
	code, body := do(t, admin, "POST", e.base+"/api/users/"+strconv.FormatInt(target.ID, 10)+"/password",
		`{"password":"reset-pass-789"}`)
	if code != http.StatusOK {
		t.Fatalf("管理员重置口令失败，状态码 %d，响应 %s", code, body)
	}

	c := e.client(t)
	if code := e.login(t, c, "operator", "reset-pass-789"); code != http.StatusOK {
		t.Fatalf("被重置口令的账号登录期望 200，实际 %d", code)
	}
	code, body = do(t, c, "GET", e.base+"/api/me", "")
	if code != http.StatusOK {
		t.Fatalf("强制改密期间读 /api/me 期望 200，实际 %d", code)
	}
	var me struct {
		MustChange bool `json:"must_change_password"`
	}
	if err := json.Unmarshal(body, &me); err != nil || !me.MustChange {
		t.Fatalf("/api/me 应返回 must_change_password=true，实际 %s", body)
	}
	if code, _ := do(t, c, "GET", e.base+"/api/bots", ""); code != http.StatusForbidden {
		t.Fatalf("强制改密期间读 /api/bots 期望 403，实际 %d", code)
	}
	if code, body := do(t, c, "POST", e.base+"/api/me/password",
		`{"old_password":"reset-pass-789","new_password":"new-pass-456"}`); code != http.StatusOK {
		t.Fatalf("强制改密期间改口令期望 200，实际 %d，响应 %s", code, body)
	}

	// 改完标记应已清掉：新口令重新登录即可正常使用控制台
	c2 := e.client(t)
	if code := e.login(t, c2, "operator", "new-pass-456"); code != http.StatusOK {
		t.Fatalf("用新口令登录期望 200，实际 %d", code)
	}
	if code, _ := do(t, c2, "GET", e.base+"/api/bots", ""); code != http.StatusOK {
		t.Fatalf("改完口令后读 /api/bots 期望 200，实际 %d", code)
	}

	// 新建账号同理：初始口令由管理员设定，首次登录也必须先改
	code, body = do(t, admin, "POST", e.base+"/api/users",
		`{"username":"newbie","password":"init-pass-123","role":2}`)
	if code != http.StatusOK {
		t.Fatalf("新建账号失败，状态码 %d，响应 %s", code, body)
	}
	fresh := e.client(t)
	if code := e.login(t, fresh, "newbie", "init-pass-123"); code != http.StatusOK {
		t.Fatalf("新账号登录期望 200，实际 %d", code)
	}
	if code, _ := do(t, fresh, "GET", e.base+"/api/bots", ""); code != http.StatusForbidden {
		t.Fatalf("新账号首次登录读 /api/bots 期望 403，实际 %d", code)
	}
}

// TestChatDeletePermission 本人可撤回自己的消息，普通用户不能撤回别人的
func TestChatDeletePermission(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "admin", testPassword, store.RoleAdmin)
	e.createUser(t, "operator", testPassword, store.RoleOperator)

	admin := e.loginOK(t, "admin")
	operator := e.loginOK(t, "operator")

	code, body := do(t, admin, "POST", e.base+"/api/chat/send", `{"kind":"text","text":"管理员发言"}`)
	if code != http.StatusOK {
		t.Fatalf("管理员发消息失败，状态码 %d", code)
	}
	var sent struct {
		Messages []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &sent); err != nil || len(sent.Messages) == 0 {
		t.Fatalf("发送响应无法解析: %s", body)
	}
	msgID := sent.Messages[0].ID

	if code, _ := do(t, operator, "DELETE",
		e.base+"/api/chat/messages/"+strconv.FormatInt(msgID, 10), ""); code != http.StatusForbidden {
		t.Fatalf("撤回他人消息期望 403，实际 %d", code)
	}
	if code, _ := do(t, admin, "DELETE",
		e.base+"/api/chat/messages/"+strconv.FormatInt(msgID, 10), ""); code != http.StatusOK {
		t.Fatalf("撤回自己的消息期望 200，实际 %d", code)
	}
}

// uploadChatFile 以 multipart/form-data 上传一个文件，返回状态码与响应体
func (e *testEnv) uploadChatFile(t *testing.T, c *http.Client, name string, data []byte) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		t.Fatalf("构造 multipart 失败: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("写入 multipart 失败: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("结束 multipart 失败: %v", err)
	}
	req, err := http.NewRequest("POST", e.base+"/api/chat/upload", &buf)
	if err != nil {
		t.Fatalf("构造上传请求失败: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取上传响应失败: %v", err)
	}
	return resp.StatusCode, body
}

// chatFileMsg 上传响应里关心的字段
type chatFileMsg struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	FileSize int64  `json:"file_size"`
	FileMime string `json:"file_mime"`
}

// decodeChatFile 从上传响应里取出第一条消息
func decodeChatFile(t *testing.T, body []byte) chatFileMsg {
	t.Helper()
	var out struct {
		Messages []chatFileMsg `json:"messages"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Messages) == 0 {
		t.Fatalf("上传响应无法解析: %s", body)
	}
	return out.Messages[0]
}

// getFile 取文件并读完响应体（响应头在返回后仍可读）
func getFile(t *testing.T, c *http.Client, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败: %v", err)
	}
	return resp, body
}

// TestChatFileUploadAndServe 聊天室文件：上传后落盘、图片内联且可缓存、其它强制下载、
// 未登录不可读、撤回时删除磁盘文件。
func TestChatFileUploadAndServe(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "operator", testPassword, store.RoleOperator)
	c := e.loginOK(t, "operator")

	// 图片：能内联预览，且带长期缓存
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR fake png bytes")
	code, body := e.uploadChatFile(t, c, "截图.png", png)
	if code != http.StatusOK {
		t.Fatalf("上传图片期望 200，实际 %d：%s", code, body)
	}
	img := decodeChatFile(t, body)
	if img.Kind != store.ChatFile || img.FileName != "截图.png" || img.FileSize != int64(len(png)) {
		t.Fatalf("文件消息不符合预期: %+v", img)
	}
	if img.FileMime != "image/png" {
		t.Fatalf("图片类型应为 image/png，实际 %q", img.FileMime)
	}
	if len(img.FileID) != 32 {
		t.Fatalf("文件 ID 长度应为 32，实际 %q", img.FileID)
	}

	resp, raw := getFile(t, c, e.base+"/api/chat/files/"+img.FileID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("读取图片期望 200，实际 %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("图片 Content-Type 应为 image/png，实际 %q", got)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "max-age=31536000") {
		t.Fatalf("图片应带长期缓存，实际 Cache-Control=%q", cc)
	}
	if !bytes.Equal(raw, png) {
		t.Fatalf("图片内容不一致: %q", raw)
	}

	// 普通文件：只能下载
	txt := []byte("hello 运维\n")
	code, body = e.uploadChatFile(t, c, "说明.txt", txt)
	if code != http.StatusOK {
		t.Fatalf("上传文本期望 200，实际 %d：%s", code, body)
	}
	doc := decodeChatFile(t, body)
	resp, raw = getFile(t, c, e.base+"/api/chat/files/"+doc.FileID)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("读取文本期望 200，实际 %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("非图片应为 application/octet-stream，实际 %q", got)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("非图片应强制下载，实际 Content-Disposition=%q", cd)
	}
	if !bytes.Equal(raw, txt) {
		t.Fatalf("文本内容不一致: %q", raw)
	}

	// 未登录不可读文件；非法 ID 直接 404
	anon := e.client(t)
	if code, _ := do(t, anon, "GET", e.base+"/api/chat/files/"+img.FileID, ""); code != http.StatusUnauthorized {
		t.Fatalf("未登录读文件期望 401，实际 %d", code)
	}
	if code, _ := do(t, c, "GET", e.base+"/api/chat/files/not-a-file", ""); code != http.StatusNotFound {
		t.Fatalf("非法文件 ID 期望 404，实际 %d", code)
	}

	// 撤回文件消息时磁盘文件一并删除
	if code, _ := do(t, c, "DELETE",
		e.base+"/api/chat/messages/"+strconv.FormatInt(img.ID, 10), ""); code != http.StatusOK {
		t.Fatalf("撤回文件消息期望 200，实际 %d", code)
	}
	if _, err := os.Stat(filepath.Join(e.files, img.FileID)); !os.IsNotExist(err) {
		t.Fatalf("撤回后文件应已删除，实际 err=%v", err)
	}
}

// TestChatSendRateLimit 连续发言会被限流，避免脚本把频道刷满
func TestChatSendRateLimit(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "operator", testPassword, store.RoleOperator)
	c := e.loginOK(t, "operator")

	limited := false
	for i := 0; i < 20; i++ {
		code, body := do(t, c, "POST", e.base+"/api/chat/send", `{"kind":"text","text":"刷屏"}`)
		switch code {
		case http.StatusOK:
		case http.StatusTooManyRequests:
			limited = true
		default:
			t.Fatalf("发言返回意外状态 %d：%s", code, body)
		}
		if limited {
			break
		}
	}
	if !limited {
		t.Fatal("连续发言 20 条仍未触发限流")
	}
}

// TestChatFilesQuota 文件目录达到上限后拒绝上传，且不在磁盘留下残骸；
// 退回上限以内后又能正常上传。
func TestChatFilesQuota(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "operator", testPassword, store.RoleOperator)
	c := e.loginOK(t, "operator")
	t.Setenv("RA_CHAT_FILES_MB", "1")

	big := bytes.Repeat([]byte{7}, 1100*1024) // 1.07MB > 1MB 上限
	code, body := e.uploadChatFile(t, c, "big.bin", big)
	if code != http.StatusInsufficientStorage {
		t.Fatalf("超配额上传期望 507，实际 %d：%s", code, body)
	}
	if entries, err := os.ReadDir(e.files); err != nil {
		t.Fatalf("读取文件目录失败: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("超配额的文件不应留在磁盘，实际 %d 个", len(entries))
	}

	// 上限内的小文件仍然可以传
	if code, body := e.uploadChatFile(t, c, "small.txt", []byte("ok")); code != http.StatusOK {
		t.Fatalf("小文件上传期望 200，实际 %d：%s", code, body)
	}
}

// TestChatFileThumb ?thumb=1 返回压到 360px 的 JPEG 缩略图并落盘缓存，
// 撤回文件消息时缩略图缓存一起删除。
func TestChatFileThumb(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "operator", testPassword, store.RoleOperator)
	c := e.loginOK(t, "operator")

	// 800x600 的真 PNG：0.45 倍正好得到 360x270
	src := image.NewRGBA(image.Rect(0, 0, 800, 600))
	for y := 0; y < 600; y++ {
		for x := 0; x < 800; x++ {
			src.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatalf("生成测试图片失败: %v", err)
	}
	code, body := e.uploadChatFile(t, c, "photo.png", pngBuf.Bytes())
	if code != http.StatusOK {
		t.Fatalf("上传图片期望 200，实际 %d：%s", code, body)
	}
	msg := decodeChatFile(t, body)

	resp, raw := getFile(t, c, e.base+"/api/chat/files/"+msg.FileID+"?thumb=1")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("缩略图期望 200/image/jpeg，实际 %d/%q",
			resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "jpeg" {
		t.Fatalf("缩略图应可解码为 jpeg，实际 %q/%v", format, err)
	}
	if cfg.Width != 360 || cfg.Height != 270 {
		t.Fatalf("缩略图尺寸应为 360x270，实际 %dx%d", cfg.Width, cfg.Height)
	}

	// 第二次读的是磁盘缓存，字节应完全一致
	if _, again := getFile(t, c, e.base+"/api/chat/files/"+msg.FileID+"?thumb=1"); !bytes.Equal(again, raw) {
		t.Fatal("两次缩略图内容不一致")
	}
	thumbPath := filepath.Join(e.files, msg.FileID+ChatThumbSuffix)
	if _, err := os.Stat(thumbPath); err != nil {
		t.Fatalf("缩略图缓存应已落盘: %v", err)
	}

	// 撤回文件消息：原图与缩略图都要删掉
	if code, _ := do(t, c, "DELETE",
		e.base+"/api/chat/messages/"+strconv.FormatInt(msg.ID, 10), ""); code != http.StatusOK {
		t.Fatalf("撤回文件消息期望 200，实际 %d", code)
	}
	if _, err := os.Stat(thumbPath); !os.IsNotExist(err) {
		t.Fatalf("撤回后缩略图缓存应已删除，实际 err=%v", err)
	}
}

// TestLoginRateLimit 连续失败后锁定，且锁定期间即使口令正确也拒绝
func TestLoginRateLimit(t *testing.T) {
	e := newTestEnv(t)
	e.createUser(t, "admin", testPassword, store.RoleAdmin)

	c := e.client(t)
	for i := 0; i < 5; i++ {
		if code := e.login(t, c, "admin", "wrong-pass"); code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误口令期望 401，实际 %d", i+1, code)
		}
	}
	if code := e.login(t, c, "admin", testPassword); code != http.StatusTooManyRequests {
		t.Fatalf("锁定后登录期望 429，实际 %d", code)
	}
}

// TestSecurityHeaders 安全响应头对静态资源与接口都生效
func TestSecurityHeaders(t *testing.T) {
	e := newTestEnv(t)
	resp, err := http.Get(e.base + "/")
	if err != nil {
		t.Fatalf("请求首页失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("首页期望 200，实际 %d", resp.StatusCode)
	}
	for name, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "",
	} {
		got := resp.Header.Get(name)
		if got == "" || (want != "" && got != want) {
			t.Fatalf("响应头 %s 期望 %q，实际 %q", name, want, got)
		}
	}
}

// TestAssetGzip 静态资源按 Accept-Encoding 返回预压缩内容，两种编码的 ETag 必须不同
func TestAssetGzip(t *testing.T) {
	e := newTestEnv(t)
	// 关掉 Transport 的透明解压，才能看到真实的 Content-Encoding 与压缩后的字节数
	c := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
		Timeout:   10 * time.Second,
	}

	get := func(accept string) (*http.Response, []byte, int) {
		t.Helper()
		req, err := http.NewRequest("GET", e.base+"/js/api.js", nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if accept != "" {
			req.Header.Set("Accept-Encoding", accept)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("请求 api.js 失败: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("api.js 期望 200，实际 %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("读取响应体失败: %v", err)
		}
		if resp.Header.Get("Content-Encoding") != "gzip" {
			return resp, raw, len(raw)
		}
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("响应体不是合法 gzip: %v", err)
		}
		out, err := io.ReadAll(zr)
		zr.Close()
		if err != nil {
			t.Fatalf("读取解压内容失败: %v", err)
		}
		return resp, out, len(raw)
	}

	gzResp, gzBody, gzSize := get("gzip")
	if gzResp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("带 Accept-Encoding: gzip 时应返回压缩内容")
	}
	plainResp, plainBody, plainSize := get("")
	if enc := plainResp.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("未协商 gzip 时不应压缩，实际 %q", enc)
	}
	if !bytes.Equal(gzBody, plainBody) {
		t.Fatalf("压缩前后内容应一致")
	}
	if !bytes.Contains(plainBody, []byte("window.UI")) {
		t.Fatalf("api.js 内容异常，未找到 window.UI")
	}
	if gzSize <= 0 || gzSize >= plainSize {
		t.Fatalf("压缩后体积应更小：gz=%d 原始=%d", gzSize, plainSize)
	}
	if gzResp.Header.Get("ETag") == plainResp.Header.Get("ETag") {
		t.Fatalf("两种编码不应共用同一个 ETag")
	}

	// 浏览器刷新时会带 If-None-Match 重新验证，应走 304 而不是重传
	req, err := http.NewRequest("GET", e.base+"/js/api.js", nil)
	if err != nil {
		t.Fatalf("构造条件请求失败: %v", err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("If-None-Match", gzResp.Header.Get("ETag"))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("条件请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("ETag 命中期望 304，实际 %d", resp.StatusCode)
	}
}
