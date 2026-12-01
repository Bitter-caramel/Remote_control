// Package desktop 被控端的远程桌面能力：抓屏 → JPEG 帧、系统声音 → PCM、
// 鼠标键盘注入。与交互终端（term 包）完全独立，互不影响。
//
// 画面走「逐帧 JPEG」而不是视频编码：零外部依赖、单 exe 离线可用、延迟最低；
// 静态画面靠变化检测直接跳过编码与发送，只有画面真的变化才占带宽。
// 平台差异收敛在 screen_*.go / input_*.go / audio_*.go 三组文件里，
// 本文件只做生命周期与并发管理，保证 user 模块在非 Windows 平台仍可编译。
package desktop

import (
	"sync"
	"time"

	"remoteassist-user/protocol"
)

// Sender 回传画面 / 声音 / 状态所需的最小能力（由 core.Client 实现）。
// 用接口而不是直接引用 core，避免 core ↔ desktop 包循环导入。
type Sender interface {
	Send(msg *protocol.Message) error
}

// Options 抓屏参数（由服务端 rd_start 下发，helper 会做范围钳制）。
type Options struct {
	Width   int // 目标宽度（像素）；高度按屏幕实际宽高比换算
	FPS     int // 目标帧率
	Quality int // JPEG 质量（30-90）
	Monitor int // 显示器序号；当前实现为整个虚拟桌面
}

const (
	DefaultWidth   = 1280
	DefaultFPS     = 15
	DefaultQuality = 70

	minWidth = 480
	maxWidth = 1920
	minFPS   = 5
	maxFPS   = 30
	minQ     = 30
	maxQ     = 90
)

func (o Options) normalized() Options {
	if o.Width < minWidth || o.Width > maxWidth {
		o.Width = DefaultWidth
	}
	if o.FPS < minFPS || o.FPS > maxFPS {
		o.FPS = DefaultFPS
	}
	if o.Quality < minQ || o.Quality > maxQ {
		o.Quality = DefaultQuality
	}
	return o
}

// Manager 远程桌面的生命周期管理器：同一时刻只有一路抓屏与一路音频。
type Manager struct {
	mu      sync.Mutex
	stopCap chan struct{}
	stopAud chan struct{}
	audio   bool
}

// NewManager 建一个远程桌面管理器（进程级，随连接创建/销毁）
func NewManager() *Manager { return &Manager{} }

// Start 开始（或按新参数重启）抓屏。重复调用会先停掉上一路。
func (m *Manager) Start(s Sender, o Options) {
	m.mu.Lock()
	if m.stopCap != nil {
		close(m.stopCap)
		m.stopCap = nil
	}
	stop := make(chan struct{})
	m.stopCap = stop
	m.mu.Unlock()

	o = o.normalized()
	go captureLoop(s, o, stop)
}

// Stop 停止抓屏（保留音频状态）
func (m *Manager) Stop() {
	m.mu.Lock()
	if m.stopCap != nil {
		close(m.stopCap)
		m.stopCap = nil
	}
	m.mu.Unlock()
	releaseAllInput() // 无人观看时把按键状态清干净
}

// StartAudio 开始采集系统声音（WASAPI 环回）。重复调用无副作用。
func (m *Manager) StartAudio(s Sender) {
	m.mu.Lock()
	if m.audio {
		m.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	m.stopAud = stop
	m.audio = true
	m.mu.Unlock()

	go func() {
		err := captureAudioLoop(s, stop)
		if err != nil {
			sendStatus(s, "声音采集不可用: "+err.Error(), 0, 0, 0, 0)
		}
		m.mu.Lock()
		m.audio = false
		m.mu.Unlock()
	}()
}

// StopAudio 停止声音采集
func (m *Manager) StopAudio() {
	m.mu.Lock()
	if m.stopAud != nil {
		close(m.stopAud)
		m.stopAud = nil
	}
	m.audio = false
	m.mu.Unlock()
}

// Input 注入一条鼠标键盘事件
func (m *Manager) Input(ev *protocol.RDInput) {
	if ev == nil {
		return
	}
	injectInput(ev)
}

// Close 连接结束：停止全部采集并释放所有按下的键/鼠标，避免被控端出现「卡键」。
func (m *Manager) Close() {
	m.Stop()
	m.StopAudio()
	releaseAllInput()
}

// capturer 一个平台相关的抓屏器：Grab 内部做变化检测，未变化时 changed=false
// 且不产生 JPEG，避免静态画面白白耗 CPU 与带宽。
type capturer interface {
	Grab() (jpeg []byte, width, height int, changed bool, err error)
	Close()
}

// captureLoop 按目标帧率抓屏：有变化才编码发送；每秒上报一次实测帧率与码率。
func captureLoop(s Sender, o Options, stop <-chan struct{}) {
	cap, err := newScreenCapturer(o)
	if err != nil {
		sendStatus(s, "画面采集不可用: "+err.Error(), 0, 0, 0, 0)
		return
	}
	defer cap.Close()

	ticker := time.NewTicker(time.Second / time.Duration(o.FPS))
	defer ticker.Stop()
	statTicker := time.NewTicker(time.Second)
	defer statTicker.Stop()

	var (
		seq          int64
		frames       int
		bytes        int
		lastW, lastH int
	)
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			jpg, w, h, changed, err := cap.Grab()
			if err != nil {
				sendStatus(s, err.Error(), 0, 0, 0, 0)
				continue
			}
			if !changed {
				continue
			}
			lastW, lastH = w, h
			seq++
			if err := s.Send(&protocol.Message{
				Type:     protocol.TypeRDFrame,
				Data:     protocol.EncodeB64(jpg),
				RDWidth:  w,
				RDHeight: h,
				RDSeq:    seq,
			}); err != nil {
				return
			}
			frames++
			bytes += len(jpg)
		case <-statTicker.C:
			sendStatus(s, "", frames, bytes/1024, lastW, lastH)
			frames, bytes = 0, 0
		}
	}
}

// sendStatus 上报状态 / 统计；errText 非空表示采集出错（浏览器据此提示）。
func sendStatus(s Sender, errText string, fps, kbps, w, h int) {
	if s == nil {
		return
	}
	_ = s.Send(&protocol.Message{
		Type:     protocol.TypeRDStatus,
		Err:      errText,
		RDFPS:    fps,
		RDKBps:   kbps,
		RDWidth:  w,
		RDHeight: h,
	})
}
