// Package desktop 远程桌面功能插件：浏览器 ⇄ helper ⇄ 被控端。
//
// 链路：
//   - 画面：被控端逐帧 JPEG（WS JSON + Base64）→ helper 解码 → 浏览器二进制帧
//     （首字节 0x01 + JPEG），慢客户端只看最新帧，不拖累被控端；
//   - 声音：被控端 PCM（int16 LE 交错）→ helper → 浏览器二进制帧（0x02 + PCM），
//     由浏览器 AudioWorklet 直接播放，不需要解码器；
//   - 键鼠：浏览器 JSON 事件 → helper 校验「操控权」→ 被控端 SendInput。
//
// 权限：能看该机器（角色 ≥ min_role）即可观看；观察者只看不能控；
// 键鼠注入用一把独占的「操控权」，避免多人同时抢鼠标。
// 会话与机器等级在推流循环里每秒复核一次，降权 / 收回 / 机器下线立即断开。
package desktop

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"remoteassist-helper/internal/auth"
	"remoteassist-helper/internal/core"
	"remoteassist-helper/internal/store"
	"remoteassist-helper/internal/webui/feat"
	"remoteassist-helper/protocol"
)

func init() {
	feat.RegisterFeature(feat.Manifest{
		ID:    "desktop",
		Name:  "远程桌面",
		Layer: "L2",
		Order: 30,
		Mount: mount,
	})
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 64 * 1024,
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true // 非浏览器客户端（脚本/测试）不带 Origin
		}
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	},
}

func mount(d feat.Deps, mux *http.ServeMux) {
	mux.Handle("GET /api/rd/{id}",
		d.Auth.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handleDesktop(d, w, r)
		})))
}

// clientMsg 浏览器 → 服务端
type clientMsg struct {
	Type    string            `json:"type"` // input | config | control | audio
	Input   *protocol.RDInput `json:"input,omitempty"`
	Width   int               `json:"width,omitempty"`
	FPS     int               `json:"fps,omitempty"`
	Quality int               `json:"quality,omitempty"`
	Action  string            `json:"action,omitempty"` // take | release
	Audio   bool              `json:"audio,omitempty"`
}

// serverMsg 服务端 → 浏览器（画面与声音走二进制帧，其余走这些 JSON）
type serverMsg struct {
	Type       string `json:"type"` // ready | stats | control | error | bye | audio
	Text       string `json:"text,omitempty"`
	CanOperate bool   `json:"can_operate,omitempty"`
	Self       bool   `json:"self,omitempty"`
	Holder     string `json:"holder,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	FPS        int    `json:"fps,omitempty"`
	KBps       int    `json:"kbps,omitempty"`
	Audio      bool   `json:"audio,omitempty"`
	SampleRate int    `json:"sample_rate,omitempty"`
	Channels   int    `json:"channels,omitempty"`
}

// recheckEvery 每 5 个 1 秒周期复查一次登录态 / 权限 / 机器在线状态
const recheckEvery = 5

func handleDesktop(d feat.Deps, w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	botID := r.PathValue("id")
	if botID == "" {
		feat.WriteError(w, http.StatusBadRequest, "缺少机器 ID")
		return
	}
	if id.Role < d.St.MinRoleOf(botID) {
		feat.WriteError(w, http.StatusForbidden, "无权访问该机器")
		return
	}
	b := d.M.Get(botID)
	if b == nil {
		feat.WriteError(w, http.StatusNotFound, "机器不在线: "+botID)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade 已写好错误响应
	}
	defer conn.Close()

	/* 会话失效（改口令 / 被踢下线 / 过期）后这条长连接也要断；
	   4001 是与前端的约定：收到就弹回登录页，而不是继续重连。 */
	stopWatch := feat.WatchSession(func() bool { return d.Auth.Valid(id.SID) }, func() {
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(4001, "登录状态已失效"), time.Now().Add(time.Second))
		_ = conn.Close()
	})
	defer stopWatch()

	display := id.DisplayName
	if display == "" {
		display = id.Username
	}
	desk := b.Desktop()
	sub := desk.Subscribe(display, id.Username, id.UserID, id.CanOperate())
	defer desk.Unsubscribe(sub.ID)

	d.Audit(id, r, store.ActionRDConnect, botID, "接入远程桌面")
	b.Log().Sys("Web 控制台接入远程桌面（%s）", id.Username)
	d.Prog.Info("远程桌面接入 bot %s，账号 %s（%s）", botID, id.Username, store.RoleName(id.Role))

	sendJSON := func(m serverMsg) error {
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteJSON(m)
	}

	// ready：告知前端能否操控、当前操控者、以及上次使用的画质参数
	if err := sendJSON(serverMsg{
		Type:       "ready",
		CanOperate: id.CanOperate(),
		Self:       sub.Controller,
		Holder:     desk.ControllerName(),
		Width:      sub.Width,
		Height:     sub.Height,
		FPS:        sub.Options.FPS,
	}); err != nil {
		return
	}

	var canOperate atomic.Bool
	canOperate.Store(id.CanOperate())

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			var m clientMsg
			if err := conn.ReadJSON(&m); err != nil {
				return
			}
			switch m.Type {
			case "input":
				// 双重闸门：当前角色可操作 + 当前持有操控权；服务端随时可能收回
				if !canOperate.Load() || !desk.IsController(sub.ID) {
					continue
				}
				ev := sanitizeInput(m.Input)
				if ev == nil {
					continue
				}
				if err := b.Send(&protocol.Message{
					Type:    protocol.TypeRDInput,
					RDInput: ev,
				}); err != nil {
					return
				}
			case "config":
				// 画面是全体共享的，画质参数只允许具备操作权限的账号调整
				if !canOperate.Load() {
					continue
				}
				desk.Restart(core.RDOptions{
					Width:   m.Width,
					FPS:     m.FPS,
					Quality: m.Quality,
				})
			case "control":
				switch m.Action {
				case "take":
					if !canOperate.Load() {
						continue
					}
					if desk.TakeControl(sub.ID) {
						d.Audit(id, r, store.ActionRDControl, botID, "取得远程桌面操控权")
					}
				case "release":
					desk.ReleaseControl(sub.ID)
				}
			case "audio":
				desk.SetWantAudio(sub.ID, m.Audio)
			}
		}
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	ticks := 0
	audioRate := 0

	for {
		select {
		case <-readDone:
			b.Log().Sys("Web 控制台断开远程桌面（%s）", id.Username)
			return

		case f, ok := <-sub.Frames:
			if !ok {
				_ = sendJSON(serverMsg{Type: "bye", Text: byeText(d, botID)})
				return
			}
			if err := writeBinary(conn, 1, f.JPEG); err != nil {
				return
			}

		case a, ok := <-sub.Audio:
			if !ok {
				_ = sendJSON(serverMsg{Type: "bye", Text: byeText(d, botID)})
				return
			}
			// 采样率 / 声道变化（或首次）时先告知前端，浏览器据此建 AudioContext
			if a.SampleRate != audioRate {
				audioRate = a.SampleRate
				if err := sendJSON(serverMsg{
					Type: "audio", Audio: true,
					SampleRate: a.SampleRate, Channels: a.Channels,
				}); err != nil {
					return
				}
			}
			if err := writeBinary(conn, 2, a.PCM); err != nil {
				return
			}

		case ev, ok := <-sub.Ctrl:
			if !ok {
				_ = sendJSON(serverMsg{Type: "bye", Text: byeText(d, botID)})
				return
			}
			switch ev.Kind {
			case "bye":
				_ = sendJSON(serverMsg{Type: "bye", Text: ev.Text})
				return
			case "error":
				_ = sendJSON(serverMsg{Type: "error", Text: ev.Text})
			case "stats":
				if err := sendJSON(serverMsg{
					Type: "stats", FPS: ev.FPS, KBps: ev.KBps,
					Width: ev.Width, Height: ev.Height,
				}); err != nil {
					return
				}
			case "control":
				if err := sendJSON(serverMsg{
					Type:       "control",
					Self:       ev.ControllerID == sub.ID,
					Holder:     ev.Holder,
					CanOperate: canOperate.Load(),
				}); err != nil {
					return
				}
			}

		case <-ticker.C:
			ticks++
			if ticks%recheckEvery != 0 {
				continue
			}
			cur := d.Auth.RoleOf(id.SID)
			if cur == 0 {
				_ = sendJSON(serverMsg{Type: "bye", Text: "登录状态已失效，请重新登录"})
				return
			}
			if cur < d.St.MinRoleOf(botID) {
				_ = sendJSON(serverMsg{Type: "bye", Text: "权限已变更，该连接被关闭"})
				return
			}
			if d.M.Get(botID) == nil {
				_ = sendJSON(serverMsg{Type: "bye", Text: "该机器已下线"})
				return
			}
			op := cur >= store.RoleOperator
			canOperate.Store(op)
			if !op && desk.IsController(sub.ID) {
				desk.ReleaseControl(sub.ID)
			}
		}
	}
}

// writeBinary 写一个二进制帧：[1 字节类型][负载]。
// 用 NextWriter 直接写，避免每帧再复制一份几十上百 KB 的 JPEG。
func writeBinary(conn *websocket.Conn, kind byte, payload []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	w, err := conn.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte{kind}); err != nil {
		_ = w.Close()
		return err
	}
	if _, err := w.Write(payload); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func byeText(d feat.Deps, botID string) string {
	if d.M.Get(botID) == nil {
		return "该机器已下线"
	}
	return "连接已结束"
}

// sanitizeInput 校验并裁剪浏览器事件：坐标钳制到 0..65535，
// 按键码与文本长度设上限，未知类型直接丢弃（服务端不能盲信前端）。
func sanitizeInput(in *protocol.RDInput) *protocol.RDInput {
	if in == nil {
		return nil
	}
	out := &protocol.RDInput{Kind: in.Kind}
	switch in.Kind {
	case "move":
		out.X, out.Y = clamp(in.X, 0, 65535), clamp(in.Y, 0, 65535)
	case "down", "up":
		if in.Button < 0 || in.Button > 2 {
			return nil
		}
		out.X, out.Y = clamp(in.X, 0, 65535), clamp(in.Y, 0, 65535)
		out.Button = in.Button
	case "wheel":
		if in.Delta == 0 {
			return nil
		}
		out.Delta = clamp(in.Delta, -1200, 1200)
	case "key":
		if in.VK < 1 || in.VK > 254 {
			return nil
		}
		out.VK = in.VK
		out.Extended = in.Extended
		out.Down = in.Down
	case "text":
		r := []rune(in.Text)
		if len(r) == 0 {
			return nil
		}
		if len(r) > 64 {
			r = r[:64]
		}
		out.Text = string(r)
	case "release":
		// 仅内部使用：操控权变化时让被控端抬起所有按下的键鼠
	default:
		return nil
	}
	return out
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
