package core

// 远程桌面（画面 + 声音 + 键鼠）：helper 侧的状态与分发。
//
// 与操作上下文（context.go）的区别：上下文是「每条操作线一个 shell」，
// 远程桌面是「每台机器一路共享画面」。因此这里不做 per-user 隔离，
// 而是：画面向所有观看者广播（慢的观看者丢旧帧，不拖累别人），
// 键鼠注入用一把「操控权」独占锁，避免两个人同时抢鼠标。

import (
	"sync"
	"time"

	"remoteassist-helper/protocol"
)

const (
	rdFrameBuf = 1  // 每个观看者只留最新一帧，慢客户端自动丢帧
	rdAudioBuf = 8  // 音频允许少量积压，丢一个包会听到咔哒声
	rdCtrlBuf  = 16 // 控制/状态消息一律不丢
)

// RDOptions 抓屏参数（服务端钳制后下发给被控端）
type RDOptions struct {
	Width   int
	FPS     int
	Quality int
}

// DefaultRDOptions 默认画质：720p / 15fps / JPEG 70，局域网与内网穿透都够用
func DefaultRDOptions() RDOptions { return RDOptions{Width: 1280, FPS: 15, Quality: 70} }

func (o RDOptions) normalized() RDOptions {
	if o.Width < 480 || o.Width > 1920 {
		o.Width = 1280
	}
	if o.FPS < 5 || o.FPS > 30 {
		o.FPS = 15
	}
	if o.Quality < 30 || o.Quality > 90 {
		o.Quality = 70
	}
	return o
}

// DesktopFrame 一帧已编码的 JPEG
type DesktopFrame struct {
	JPEG          []byte
	Width, Height int
	Seq           int64
	At            time.Time
}

// DesktopAudio 一段 int16 LE 交错 PCM
type DesktopAudio struct {
	PCM        []byte
	SampleRate int
	Channels   int
	Seq        int64
}

// DesktopEvent 下发给观看者的状态类消息（画面/音频走独立通道）
type DesktopEvent struct {
	Kind          string // control | stats | error | audio | bye
	Text          string
	Width, Height int
	FPS           int
	KBps          int
	ControllerID  int
	Holder        string
	Audio         bool
}

// desktopSub 一个观看者。所有字段只在 Desktop.mu 内读写。
type desktopSub struct {
	id         int
	canOperate bool
	display    string
	username   string
	userID     int64

	frames chan *DesktopFrame
	audio  chan *DesktopAudio
	ctrl   chan DesktopEvent

	wantAudio bool
}

// DesktopSubscription 交给 WebSocket 桥接协程的只读句柄
type DesktopSubscription struct {
	ID         int
	Frames     <-chan *DesktopFrame
	Audio      <-chan *DesktopAudio
	Ctrl       <-chan DesktopEvent
	CanOperate bool
	Controller bool
	Options    RDOptions
	Width      int // 最近一帧的尺寸（尚无帧时为 0）
	Height     int
}

// Desktop 一台机器的远程桌面状态
type Desktop struct {
	bot *BOT

	mu         sync.Mutex
	subs       map[int]*desktopSub
	nextID     int
	controller int // 当前持有操控权的 sub id；0 表示无人操控
	opts       RDOptions
	streaming  bool
	audio      bool
	lastFrame  *DesktopFrame
	lastW      int
	lastH      int
	fps        int
	kbps       int
}

func newDesktop(b *BOT) *Desktop {
	return &Desktop{
		bot:  b,
		subs: make(map[int]*desktopSub),
		opts: DefaultRDOptions(),
	}
}

// Desktop 返回该机器的远程桌面状态（BOT 创建时已初始化）
func (b *BOT) Desktop() *Desktop { return b.desktop }

// CloseDesktop 机器下线 / 被新连接取代时，通知所有观看者并清空状态
func (b *BOT) CloseDesktop(reason string) {
	if b.desktop == nil {
		return
	}
	b.desktop.closeAll(reason)
}

// PushDesktopFrame 被控端回传的一帧 JPEG（由 uplink 读循环调用）
func (b *BOT) PushDesktopFrame(jpeg []byte, w, h int, seq int64) {
	if b.desktop == nil {
		return
	}
	b.desktop.pushFrame(&DesktopFrame{JPEG: jpeg, Width: w, Height: h, Seq: seq, At: time.Now()})
}

// PushDesktopAudio 被控端回传的一段 PCM（由 uplink 读循环调用）
func (b *BOT) PushDesktopAudio(pcm []byte, sampleRate, channels int, seq int64) {
	if b.desktop == nil {
		return
	}
	b.desktop.pushAudio(&DesktopAudio{PCM: pcm, SampleRate: sampleRate, Channels: channels, Seq: seq})
}

// PushDesktopStatus 被控端回传的抓屏状态 / 统计（Err 非空表示采集出错）
func (b *BOT) PushDesktopStatus(errText string, fps, kbps, w, h int) {
	if b.desktop == nil {
		return
	}
	b.desktop.pushStatus(errText, fps, kbps, w, h)
}

// Subscribe 加入一个观看者。第一个观看者会触发被控端开始推流；
// 若当前无人操控且该观看者可操作，则自动获得操控权。
func (d *Desktop) Subscribe(display, username string, userID int64, canOperate bool) *DesktopSubscription {
	if display == "" {
		display = username
	}

	var (
		startMsg *protocol.Message
		last     *DesktopFrame
	)

	d.mu.Lock()
	d.nextID++
	sub := &desktopSub{
		id:         d.nextID,
		canOperate: canOperate,
		display:    display,
		username:   username,
		userID:     userID,
		frames:     make(chan *DesktopFrame, rdFrameBuf),
		audio:      make(chan *DesktopAudio, rdAudioBuf),
		ctrl:       make(chan DesktopEvent, rdCtrlBuf),
	}
	d.subs[sub.id] = sub
	if canOperate && d.controller == 0 {
		d.controller = sub.id
	}
	if !d.streaming {
		d.streaming = true
		d.lastW, d.lastH, d.fps, d.kbps = 0, 0, 0, 0
		startMsg = d.startMsgLocked()
	}
	// 新接入者立刻看到上一帧，避免白屏等下一帧
	if d.lastFrame != nil {
		last = d.lastFrame
	}
	// 通知（含新接入者）当前操控者是谁
	ev := DesktopEvent{Kind: "control", ControllerID: d.controller, Holder: d.controllerNameLocked()}
	d.broadcastCtrlLocked(ev)
	opts, w, h := d.opts, d.lastW, d.lastH
	isController := d.controller == sub.id
	d.mu.Unlock()

	if startMsg != nil {
		if err := d.bot.Send(startMsg); err != nil {
			d.bot.Log().Sys("远程桌面启动推流失败: %v", err)
		} else {
			d.bot.Log().Sys("远程桌面开始推流（宽 %d，%dfps，质量 %d）",
				opts.Width, opts.FPS, opts.Quality)
		}
	}
	if last != nil {
		pushLatest(sub.frames, last)
	}

	return &DesktopSubscription{
		ID:         sub.id,
		Frames:     sub.frames,
		Audio:      sub.audio,
		Ctrl:       sub.ctrl,
		CanOperate: canOperate,
		Controller: isController,
		Options:    opts,
		Width:      w,
		Height:     h,
	}
}

// Unsubscribe 移除观看者：关闭其通道；若它是操控者则把操控权交给下一个人；
// 最后一个观看者离开时通知被控端停止推流（省 CPU / 带宽）。
func (d *Desktop) Unsubscribe(id int) {
	var (
		stopMsg      *protocol.Message
		audioStopMsg *protocol.Message
		ctrlChanged  bool
	)
	d.mu.Lock()
	sub, ok := d.subs[id]
	if !ok {
		d.mu.Unlock()
		return
	}
	delete(d.subs, id)
	close(sub.frames)
	close(sub.audio)
	close(sub.ctrl)

	if d.controller == id {
		d.controller = d.pickControllerLocked()
		ctrlChanged = true
		d.broadcastCtrlLocked(DesktopEvent{
			Kind:         "control",
			ControllerID: d.controller,
			Holder:       d.controllerNameLocked(),
		})
	}
	if len(d.subs) == 0 {
		d.streaming = false
		d.audio = false
		d.lastFrame = nil
		d.lastW, d.lastH = 0, 0
		stopMsg = &protocol.Message{Type: protocol.TypeRDStop}
		audioStopMsg = &protocol.Message{Type: protocol.TypeRDAudioStop}
	}
	d.mu.Unlock()

	if ctrlChanged {
		_ = d.bot.Send(releaseInputMsg())
	}
	if audioStopMsg != nil {
		_ = d.bot.Send(audioStopMsg)
	}
	if stopMsg != nil {
		_ = d.bot.Send(stopMsg)
		d.bot.Log().Sys("远程桌面停止推流（无人观看）")
	}
}

// TakeControl 抢占操控权（前一位操控者会被通知失去控制）
func (d *Desktop) TakeControl(id int) bool {
	d.mu.Lock()
	sub, ok := d.subs[id]
	if !ok || !sub.canOperate {
		d.mu.Unlock()
		return false
	}
	if d.controller == id {
		d.mu.Unlock()
		return true
	}
	d.controller = id
	d.broadcastCtrlLocked(DesktopEvent{
		Kind:         "control",
		ControllerID: id,
		Holder:       d.controllerNameLocked(),
	})
	d.mu.Unlock()

	// 换人操控前先让被控端抬起上一位按下的键鼠，避免「Ctrl 一直按着」
	_ = d.bot.Send(releaseInputMsg())
	return true
}

// ReleaseControl 主动放弃操控权
func (d *Desktop) ReleaseControl(id int) {
	d.mu.Lock()
	if d.controller != id {
		d.mu.Unlock()
		return
	}
	d.controller = 0
	d.broadcastCtrlLocked(DesktopEvent{Kind: "control", ControllerID: 0})
	d.mu.Unlock()
	_ = d.bot.Send(releaseInputMsg())
}

// IsController 该观看者当前是否持有操控权（输入闸门）
func (d *Desktop) IsController(id int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.controller == id
}

// ControllerName 当前操控者展示名
func (d *Desktop) ControllerName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.controllerNameLocked()
}

// Restart 按新参数重启抓屏（声音不受影响）
func (d *Desktop) Restart(opts RDOptions) {
	opts = opts.normalized()

	d.mu.Lock()
	d.opts = opts
	var msg *protocol.Message
	if d.streaming {
		msg = d.startMsgLocked()
	}
	d.mu.Unlock()

	if msg != nil {
		_ = d.bot.Send(msg)
	}
}

// SetWantAudio 某个观看者开关声音；只要还有人在听就保持采集
func (d *Desktop) SetWantAudio(id int, on bool) {
	var start, stop *protocol.Message
	d.mu.Lock()
	sub, ok := d.subs[id]
	if !ok {
		d.mu.Unlock()
		return
	}
	sub.wantAudio = on

	any := false
	for _, s := range d.subs {
		if s.wantAudio {
			any = true
			break
		}
	}
	if any && !d.audio {
		d.audio = true
		start = &protocol.Message{Type: protocol.TypeRDAudioStart}
	}
	if !any && d.audio {
		d.audio = false
		stop = &protocol.Message{Type: protocol.TypeRDAudioStop}
	}
	d.mu.Unlock()

	if start != nil {
		_ = d.bot.Send(start)
		d.bot.Log().Sys("远程桌面开启声音采集")
	}
	if stop != nil {
		_ = d.bot.Send(stop)
	}
}

// pushFrame 收一帧画面并广播：每个观看者只保留最新帧，慢的自然丢帧
func (d *Desktop) pushFrame(f *DesktopFrame) {
	d.mu.Lock()
	d.lastFrame = f
	d.lastW, d.lastH = f.Width, f.Height
	for _, s := range d.subs {
		pushLatest(s.frames, f)
	}
	d.mu.Unlock()
}

// pushAudio 收一段 PCM 并只发给开启了声音的观看者
func (d *Desktop) pushAudio(a *DesktopAudio) {
	d.mu.Lock()
	for _, s := range d.subs {
		if !s.wantAudio {
			continue
		}
		select {
		case s.audio <- a:
		default:
			select {
			case <-s.audio:
			default:
			}
			select {
			case s.audio <- a:
			default:
			}
		}
	}
	d.mu.Unlock()
}

// pushStatus 收被控端的状态/统计并广播
func (d *Desktop) pushStatus(errText string, fps, kbps, w, h int) {
	var ev DesktopEvent
	d.mu.Lock()
	if fps >= 0 {
		d.fps = fps
	}
	if kbps >= 0 {
		d.kbps = kbps
	}
	if w > 0 && h > 0 {
		d.lastW, d.lastH = w, h
	}
	if errText != "" {
		ev = DesktopEvent{Kind: "error", Text: errText}
	} else {
		ev = DesktopEvent{
			Kind: "stats", FPS: d.fps, KBps: d.kbps,
			Width: d.lastW, Height: d.lastH,
		}
	}
	d.broadcastCtrlLocked(ev)
	d.mu.Unlock()
}

// pushError 直接广播一条错误（例如参数非法）
func (d *Desktop) pushError(text string) {
	d.mu.Lock()
	d.broadcastCtrlLocked(DesktopEvent{Kind: "error", Text: text})
	d.mu.Unlock()
}

func (d *Desktop) closeAll(reason string) {
	d.mu.Lock()
	for _, s := range d.subs {
		select {
		case s.ctrl <- DesktopEvent{Kind: "bye", Text: reason}:
		default:
		}
		close(s.frames)
		close(s.audio)
		close(s.ctrl)
	}
	d.subs = make(map[int]*desktopSub)
	d.controller = 0
	d.streaming = false
	d.audio = false
	d.lastFrame = nil
	d.mu.Unlock()
}

func (d *Desktop) startMsgLocked() *protocol.Message {
	return &protocol.Message{
		Type:      protocol.TypeRDStart,
		RDWidth:   d.opts.Width,
		RDFPS:     d.opts.FPS,
		RDQuality: d.opts.Quality,
	}
}

func (d *Desktop) pickControllerLocked() int {
	best := 0
	for id, s := range d.subs {
		if !s.canOperate {
			continue
		}
		if best == 0 || id < best {
			best = id
		}
	}
	return best
}

func (d *Desktop) controllerNameLocked() string {
	if s, ok := d.subs[d.controller]; ok {
		return s.display
	}
	return ""
}

func (d *Desktop) broadcastCtrlLocked(ev DesktopEvent) {
	for _, s := range d.subs {
		select {
		case s.ctrl <- ev:
		default: // 状态消息允许丢，不能阻塞 uplink
		}
	}
}

// releaseInputMsg 让被控端抬起所有按下的键鼠（操控权转移 / 断开时用）
func releaseInputMsg() *protocol.Message {
	return &protocol.Message{
		Type:    protocol.TypeRDInput,
		RDInput: &protocol.RDInput{Kind: "release"},
	}
}

// pushLatest 向容量 1 的通道推最新值：满了就丢掉旧帧再放新帧。
func pushLatest[T any](ch chan *T, v *T) {
	select {
	case ch <- v:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- v:
	default:
	}
}
