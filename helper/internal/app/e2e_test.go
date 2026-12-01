package app

// 端到端回归测试：
// 注册 → 本地 IPC 终端窗口桥接（输入/输出/鉴权/多窗口广播/下线通知）→ bye/心跳销毁。

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"remoteassist-helper/internal/core"
	"remoteassist-helper/internal/ipc"
	"remoteassist-helper/internal/panel"
	"remoteassist-helper/internal/store"
	"remoteassist-helper/internal/uplink"
	"remoteassist-helper/logx"
	"remoteassist-helper/protocol"
)

// newTestStore 连接测试用 PostgreSQL（RA_TEST_PG_DSN）并清空业务表。
// 未设置该环境变量时跳过：e2e 需要真实数据库，连不上不应让 go test 失败。
func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("RA_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("未设置 RA_TEST_PG_DSN，跳过数据库测试")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("连接测试数据库失败: %v", err)
	}
	if _, err := db.Exec(`TRUNCATE users, bots, sessions, audit_log, contexts,
		context_grants, context_requests, context_segments, replay_settings,
		user_prefs, chat_messages RESTART IDENTITY CASCADE`); err != nil {
		db.Close()
		t.Fatalf("清空测试数据失败: %v", err)
	}
	db.Close()

	st, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// newTestServer 用 httptest 起一个真实的远程 WebSocket 服务（user 端连入侧）
func newTestServer(t *testing.T, m *core.Manager, prog *logx.ProgramLog) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(uplink.Handler(m, prog, newTestStore(t)))
	t.Cleanup(ts.Close)
	return ts
}

// fakeClient 模拟用户端：注册后把收到的终端输入回显为输出（模拟 shell）
func fakeClient(t *testing.T, url, userID string) (*websocket.Conn, string) {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	if err := conn.WriteJSON(protocol.Message{
		Type:   protocol.TypeRegister,
		UserID: userID,
		Name:   "fake-" + userID,
		OS:     "test/os (1.0)",
	}); err != nil {
		t.Fatalf("发送注册失败: %v", err)
	}
	var ack protocol.Message
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("等待注册应答失败: %v", err)
	}
	if ack.Type != protocol.TypeRegisterAck || ack.UserID == "" {
		t.Fatalf("注册应答异常: %+v", ack)
	}
	go func() {
		for {
			var msg protocol.Message
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			switch msg.Type {
			case protocol.TypeCtxOpen:
				// 上下文开启/复用：回 ctx_opened，并补一段「提示符」历史
				_ = conn.WriteJSON(protocol.Message{
					Type:  protocol.TypeCtxOpened,
					CtxID: msg.CtxID,
				})
			case protocol.TypeInput:
				p, err := protocol.DecodeB64(msg.Data)
				if err != nil {
					continue
				}
				resp := append(append([]byte{}, p...), []byte("E2E-RESPONSE\r\n")...)
				_ = conn.WriteJSON(protocol.Message{
					Type:  protocol.TypeOutput,
					CtxID: msg.CtxID, // 必须按上下文回传，否则服务端无法路由
					Data:  protocol.EncodeB64(resp),
				})
			case protocol.TypeExec:
				p, err := protocol.DecodeB64(msg.Data)
				if err != nil {
					continue
				}
				resp := append(append([]byte{}, p...), []byte(" EXEC-OK")...)
				_ = conn.WriteJSON(protocol.Message{
					Type:     protocol.TypeExecResult,
					MsgID:    msg.MsgID,
					Data:     protocol.EncodeB64(resp),
					ExitCode: 7,
				})
			}
		}
	}()
	return conn, ack.UserID
}

// attachDial 模拟一个弹出的终端窗口，连本地 IPC 完成接入握手
func attachDial(t *testing.T, srv *ipc.Server, botID, token string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+srv.Addr()+"/attach", nil)
	if err != nil {
		t.Fatalf("IPC 拨号失败: %v", err)
	}
	if err := conn.WriteJSON(protocol.Message{
		Type: protocol.TypeAttach, UserID: botID, Data: token,
	}); err != nil {
		t.Fatalf("发送接入请求失败: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ack protocol.Message
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("等待接入应答失败: %v", err)
	}
	conn.SetReadDeadline(time.Time{})
	if ack.Type != protocol.TypeAttachAck {
		t.Fatalf("接入应答类型异常: %+v", ack)
	}
	if ack.Data != "ok" {
		t.Fatalf("接入被拒: %s", ack.Data)
	}
	return conn
}

// waitOnline 等待机器进入在线列表。
// 注册应答先于「上线登记」发出（见 uplink.serveBot：先 ack 再落库 + Register），
// 落库改成 PostgreSQL 后多了一次网络往返，测试不能假设 ack 返回时机器已经在线。
func waitOnline(t *testing.T, m *core.Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if m.Get(id) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待机器上线超时: %s", id)
}

func TestEndToEnd(t *testing.T) {
	dir := t.TempDir()
	prog, err := logx.NewProgramLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prog.Close() })
	botslog := logx.NewBotsLog(dir)
	m := core.NewManager(dir, prog, botslog)

	// 远程接入侧
	ts := newTestServer(t, m, prog)
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	// 本地终端窗口 IPC
	srv, err := ipc.NewServer(m, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn1, id1 := fakeClient(t, url, "")
	if !strings.HasPrefix(id1, "B") {
		t.Fatalf("分配的 botID 格式异常: %s", id1)
	}
	conn2, id2 := fakeClient(t, url, "Btest0001")
	defer conn1.Close()
	defer conn2.Close()
	waitOnline(t, m, id1)
	waitOnline(t, m, id2)

	// --- 鉴权失败：错误令牌 ---
	bad, _, err := websocket.DefaultDialer.Dial("ws://"+srv.Addr()+"/attach", nil)
	if err != nil {
		t.Fatal(err)
	}
	bad.WriteJSON(protocol.Message{Type: protocol.TypeAttach, UserID: id2, Data: "wrong-token"})
	bad.SetReadDeadline(time.Now().Add(3 * time.Second))
	var badAck protocol.Message
	bad.ReadJSON(&badAck)
	if badAck.Data == "ok" {
		t.Error("错误令牌不应接入成功")
	}
	bad.Close()

	// --- 正常接入 + 输入输出桥接 ---
	term := attachDial(t, srv, id2, srv.Token())
	defer term.Close()
	term.WriteJSON(protocol.Message{Type: protocol.TypeInput, Data: protocol.EncodeB64([]byte("whoami\r\n"))})

	// 读取桥接输出，直到看到模拟响应（gorilla 读超时后连接不可恢复，只设一次总 deadline）
	term.SetReadDeadline(time.Now().Add(3 * time.Second))
	got := ""
	for {
		var msg protocol.Message
		if err := term.ReadJSON(&msg); err != nil {
			break
		}
		if msg.Type == protocol.TypeOutput {
			p, _ := protocol.DecodeB64(msg.Data)
			got += string(p)
			if strings.Contains(got, "E2E-RESPONSE") {
				break
			}
		}
	}
	if !strings.Contains(got, "whoami") || !strings.Contains(got, "E2E-RESPONSE") {
		t.Fatalf("终端桥接输出异常: %q", got)
	}

	// --- 同一 bot 允许第二个接入者（多窗口/多浏览器共用同一台机器）---
	dup := attachDial(t, srv, id2, srv.Token())
	defer dup.Close()
	dup.WriteJSON(protocol.Message{Type: protocol.TypeInput, Data: protocol.EncodeB64([]byte("dup\r\n"))})
	dup.SetReadDeadline(time.Now().Add(3 * time.Second))
	dupGot := ""
	for {
		var msg protocol.Message
		if err := dup.ReadJSON(&msg); err != nil {
			break
		}
		if msg.Type == protocol.TypeOutput {
			p, _ := protocol.DecodeB64(msg.Data)
			dupGot += string(p)
			if strings.Contains(dupGot, "dup") && strings.Contains(dupGot, "E2E-RESPONSE") {
				break
			}
		}
	}
	if !strings.Contains(dupGot, "E2E-RESPONSE") {
		t.Fatalf("第二接入者应能同时收到广播输出，实际: %q", dupGot)
	}

	// --- botlog 终端录像包含桥接内容 ---
	botlogContent, err := logx.ReadBotLog(dir, id2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(botlogContent, "whoami") || !strings.Contains(botlogContent, "E2E-RESPONSE") {
		t.Errorf("botlog 终端录像缺少内容:\n%s", botlogContent)
	}

	// --- 机器下线 → 终端窗口收到 bye（ticker 周期 1s，给 4s 总时限）---
	_ = conn2.WriteJSON(protocol.Message{Type: protocol.TypeBye})
	term.SetReadDeadline(time.Now().Add(4 * time.Second))
	gotBye := false
	for {
		var msg protocol.Message
		if err := term.ReadJSON(&msg); err != nil {
			break
		}
		t.Logf("bye 阶段收到消息: %+v", msg)
		if msg.Type == protocol.TypeBye {
			gotBye = true
			break
		}
	}
	if !gotBye {
		t.Error("机器下线后终端窗口应收到 bye 通知")
	}

	// 面板基本命令仍然正常（bot 不再走内嵌路径）
	script := "bots\nlog --bots\nexit\n"
	var out bytes.Buffer
	panel.RunPanel(strings.NewReader(script), &out, m, prog, botslog, srv)
	console := out.String()
	if !strings.Contains(console, id1) {
		t.Errorf("bots 输出缺少在线机器:\n%s", console)
	}

	// 心跳销毁路径：3 个周期无心跳 → 下线
	b := m.Get(id1)
	if b == nil {
		t.Fatal("bot 应在线")
	}
	m.Miss(b)
	if !b.Buffered || m.Get(id1) == nil {
		t.Error("第 1 次丢失后应进入缓存区且仍在 bots 列表")
	}
	m.Miss(b)
	m.Miss(b)
	if m.Get(id1) != nil {
		t.Error("3 个周期无心跳后 bot 应已下线")
	}
}

// cliDial 模拟 helper.exe -cli：连 /cli 完成令牌握手
func cliDial(t *testing.T, srv *ipc.Server, token string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+srv.Addr()+"/cli", nil)
	if err != nil {
		t.Fatalf("CLI 拨号失败: %v", err)
	}
	conn.WriteJSON(protocol.Message{Type: protocol.TypeCLIHello, Data: token})
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ack protocol.Message
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("CLI 握手应答失败: %v", err)
	}
	if ack.Type != protocol.TypeCLIHelloAck || ack.Data != "ok" {
		t.Fatalf("CLI 握手被拒: %+v", ack)
	}
	conn.SetReadDeadline(time.Time{})
	return conn
}

func TestCLIFlow(t *testing.T) {
	dir := t.TempDir()
	prog, _ := logx.NewProgramLog(dir)
	t.Cleanup(func() { _ = prog.Close() })
	m := core.NewManager(dir, prog, logx.NewBotsLog(dir))
	ts := newTestServer(t, m, prog)
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	srv, err := ipc.NewServer(m, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn, id := fakeClient(t, url, "Bclitest1")
	defer conn.Close()
	waitOnline(t, m, id)

	// 发现文件已写入
	if data, err := os.ReadFile(filepath.Join(dir, ipc.EndpointFileName)); err != nil ||
		!strings.Contains(string(data), srv.Addr()) {
		t.Errorf("endpoint 发现文件异常: %v %s", err, data)
	}

	// --- 错误令牌拒绝 ---
	bad, _, _ := websocket.DefaultDialer.Dial("ws://"+srv.Addr()+"/cli", nil)
	bad.WriteJSON(protocol.Message{Type: protocol.TypeCLIHello, Data: "nope"})
	bad.SetReadDeadline(time.Now().Add(3 * time.Second))
	var badAck protocol.Message
	bad.ReadJSON(&badAck)
	if badAck.Data == "ok" {
		t.Error("CLI 错误令牌不应通过")
	}
	bad.Close()

	c := cliDial(t, srv, srv.Token())
	defer c.Close()

	// --- list ---
	c.WriteJSON(protocol.Message{Type: protocol.TypeCLIList})
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var list protocol.Message
	if err := c.ReadJSON(&list); err != nil || list.Type != protocol.TypeCLIListAck {
		t.Fatalf("list 应答异常: %+v err=%v", list, err)
	}
	if !strings.Contains(list.Data, id) {
		t.Errorf("list 结果缺少 bot: %s", list.Data)
	}
	var infos []core.BotInfo
	if json.Unmarshal([]byte(list.Data), &infos) != nil || len(infos) != 1 || infos[0].ID != id {
		t.Errorf("list JSON 解析异常: %s", list.Data)
	}
	if infos[0].Name != "fake-"+id || infos[0].OS != "test/os (1.0)" {
		t.Errorf("list 缺少 name/os 透传: %+v", infos[0])
	}

	// --- exec 全链路：输出与退出码 ---
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	c.WriteJSON(protocol.Message{
		Type:    protocol.TypeCLIExec,
		UserID:  id,
		MsgID:   "m-1",
		Data:    protocol.EncodeB64([]byte("whoami")),
		Timeout: 10,
	})
	var res protocol.Message
	if err := c.ReadJSON(&res); err != nil {
		t.Fatalf("exec 应答失败: %v", err)
	}
	if res.Type != protocol.TypeCLIResult || res.MsgID != "m-1" || res.ExitCode != 7 {
		t.Fatalf("exec 结果异常: %+v", res)
	}
	out, _ := protocol.DecodeB64(res.Data)
	if string(out) != "whoami EXEC-OK" {
		t.Fatalf("exec 输出异常: %q", out)
	}

	// --- exec 不存在的 bot → 立即错误 ---
	c.WriteJSON(protocol.Message{
		Type:   protocol.TypeCLIExec,
		UserID: "Bmissing",
		MsgID:  "m-2",
		Data:   protocol.EncodeB64([]byte("ver")),
	})
	var errMsg protocol.Message
	if err := c.ReadJSON(&errMsg); err != nil || errMsg.Type != protocol.TypeCLIError {
		t.Fatalf("离线 bot exec 应返回错误: %+v err=%v", errMsg, err)
	}

	// --- botlog 记录了 Agent 审计 ---
	bl, err := logx.ReadBotLog(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bl, "[AGENT] CMD > whoami") ||
		!strings.Contains(bl, "[AGENT] OUT < exit=7 whoami EXEC-OK") {
		t.Errorf("botlog 缺少 Agent 审计:\n%s", bl)
	}
}

// regBotOnce 用一个给定的 botID 与令牌发一次注册，返回连接与应答（不做断言）。
func regBotOnce(t *testing.T, url, botID, token string) (*websocket.Conn, protocol.Message) {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	if err := conn.WriteJSON(protocol.Message{
		Type:   protocol.TypeRegister,
		UserID: botID,
		Token:  token,
		Name:   "token-test",
		OS:     "test/os (1.0)",
	}); err != nil {
		t.Fatalf("发送注册失败: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var ack protocol.Message
	_ = conn.ReadJSON(&ack) // 被拒绝时服务端也会先回一帧带 Err 的应答
	return conn, ack
}

// TestBotRegisterToken 机器注册令牌：首次下发、之后必须带对，
// 否则只看得到 botID 的人就能顶替这台机器。
func TestBotRegisterToken(t *testing.T) {
	dir := t.TempDir()
	prog, err := logx.NewProgramLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prog.Close() })
	m := core.NewManager(dir, prog, logx.NewBotsLog(dir))
	ts := newTestServer(t, m, prog)
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	// 1) 首次上线：分配 botID 并下发令牌
	conn1, ack1 := regBotOnce(t, url, "", "")
	defer conn1.Close()
	if ack1.UserID == "" || ack1.Token == "" {
		t.Fatalf("首次注册应分配 ID 并下发令牌: %+v", ack1)
	}
	botID, token := ack1.UserID, ack1.Token
	waitOnline(t, m, botID)

	// 2) 用错误令牌冒充同一台机器：必须被拒绝，真正的机器保持在线
	conn2, ack2 := regBotOnce(t, url, botID, "deadbeef")
	defer conn2.Close()
	if ack2.Err == "" {
		t.Fatalf("错误令牌不应通过注册: %+v", ack2)
	}
	if m.Get(botID) == nil {
		t.Fatal("错误令牌不应踢掉在线机器")
	}

	// 3) 带正确令牌重连：通过，并沿用同一个 botID
	conn3, ack3 := regBotOnce(t, url, botID, token)
	defer conn3.Close()
	if ack3.Err != "" || ack3.UserID != botID {
		t.Fatalf("正确令牌应通过注册: %+v", ack3)
	}
}
