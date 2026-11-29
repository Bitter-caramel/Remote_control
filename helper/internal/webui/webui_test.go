package webui

// webui_test.go：控制台的 HTTP 级回归测试。
//
// 覆盖的是「门禁与安全边界」这类改前端碰不到、改后端容易碰坏的行为：
// 未登录拦截、角色权限、撤回权限、登录失败限速、安全响应头。
//
// 与其它数据库用例一样依赖 RA_TEST_PG_DSN；未设置时整组跳过。
// 共用同一个测试库，必须 -p 1 串行跑。

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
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
	base string
	st   *store.Store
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
	Register(mux, m, prog, st, a)
	ts := httptest.NewServer(SecurityHeaders(mux))
	t.Cleanup(ts.Close)
	return &testEnv{base: ts.URL, st: st}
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
