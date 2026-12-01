//go:build windows

package desktop

// Windows 鼠标键盘注入：统一走 SendInput（与真实硬件输入同一路径，
// 游戏/全屏程序也能收到）。鼠标坐标用「绝对 + 虚拟桌面」模式，
// 因此浏览器只需传 0..65535 的归一化坐标，与被控端分辨率、多屏布局无关。
//
// 已知边界：Ctrl+Alt+Del（SAS）无法由 SendInput 注入；以管理员运行的程序
// 处于更高完整性级别时，普通权限的 user.exe 会被 UIPI 拦截——需以管理员运行。

import (
	"sync"
	"unicode/utf16"
	"unsafe"

	"remoteassist-user/protocol"
)

var procSendInput = user32.NewProc("SendInput")

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove        = 0x0001
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseWheel       = 0x0800
	mouseAbsolute    = 0x8000
	mouseVirtualDesk = 0x4000

	keyEventExtended = 0x0001
	keyEventUp       = 0x0002
	keyEventUnicode  = 0x0004
)

type mouseInput struct {
	dx          int32
	dy          int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type keybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

// winInput 对应 Win32 的 INPUT：4 字节类型 + 4 字节对齐 + 32 字节联合体。
// 用字节数组承载联合体，鼠标/键盘结构按需强转，避免两个不兼容的联合字段。
type winInput struct {
	typ  uint32
	_    uint32
	data [32]byte
}

func (w *winInput) mouse() *mouseInput {
	return (*mouseInput)(unsafe.Pointer(&w.data[0]))
}

func (w *winInput) kbd() *keybdInput {
	return (*keybdInput)(unsafe.Pointer(&w.data[0]))
}

var (
	inputMu       sync.Mutex
	pressedKeys   = map[uint16]bool{} // vk → 是否扩展键
	pressedButton = map[int]bool{}
)

// captureRegion 当前画面覆盖的屏幕区域（默认主显示器）与整个虚拟桌面的关系。
// 浏览器传来的坐标是相对画面的 0..65535，而 SendInput 的绝对坐标是相对
// 整个虚拟桌面，多屏时必须先做这层换算，否则鼠标会点偏。
type captureRegion struct {
	srcX, srcY, srcW, srcH     int // 画面覆盖的屏幕区域（虚拟桌面坐标系）
	virtX, virtY, virtW, virtH int // 整个虚拟桌面
}

var (
	regionMu sync.Mutex
	region   = captureRegion{srcW: 1, srcH: 1, virtW: 1, virtH: 1}
)

func setCaptureRegion(r captureRegion) {
	regionMu.Lock()
	region = r
	regionMu.Unlock()
}

func clampVal(v int) int {
	if v < 0 {
		return 0
	}
	if v > 65535 {
		return 65535
	}
	return v
}

func clampNorm(v int) int32 { return int32(clampVal(v)) }

// normToVirtual 画面内归一化坐标 → 虚拟桌面绝对坐标（0..65535）
func normToVirtual(nx, ny int) (int32, int32) {
	regionMu.Lock()
	r := region
	regionMu.Unlock()

	if r.srcW <= 1 || r.srcH <= 1 || r.virtW <= 1 || r.virtH <= 1 {
		return clampNorm(nx), clampNorm(ny)
	}
	sx := r.srcX + clampVal(nx)*(r.srcW-1)/65535
	sy := r.srcY + clampVal(ny)*(r.srcH-1)/65535
	vx := (sx - r.virtX) * 65535 / (r.virtW - 1)
	vy := (sy - r.virtY) * 65535 / (r.virtH - 1)
	return clampNorm(vx), clampNorm(vy)
}

func sendInputs(list []winInput) {
	if len(list) == 0 {
		return
	}
	procSendInput.Call(
		uintptr(len(list)),
		uintptr(unsafe.Pointer(&list[0])),
		unsafe.Sizeof(list[0]),
	)
}

func makeMouse(flags uint32, x, y int, data int32) winInput {
	var in winInput
	in.typ = inputMouse
	mi := in.mouse()
	mi.dx = clampNorm(x)
	mi.dy = clampNorm(y)
	mi.dwFlags = flags
	mi.mouseData = uint32(data)
	return in
}

func makeKey(vk, scan uint16, flags uint32) winInput {
	var in winInput
	in.typ = inputKeyboard
	ki := in.kbd()
	ki.wVk = vk
	ki.wScan = scan
	ki.dwFlags = flags
	return in
}

func mouseButtonFlags(button int, down bool) uint32 {
	switch button {
	case 1:
		if down {
			return mouseMiddleDown
		}
		return mouseMiddleUp
	case 2:
		if down {
			return mouseRightDown
		}
		return mouseRightUp
	default:
		if down {
			return mouseLeftDown
		}
		return mouseLeftUp
	}
}

// injectInput 注入一条事件。移动/按下/抬起都带上坐标，避免事件顺序抖动导致点偏。
func injectInput(ev *protocol.RDInput) {
	switch ev.Kind {
	case "move":
		x, y := normToVirtual(ev.X, ev.Y)
		sendInputs([]winInput{makeMouse(mouseMove|mouseAbsolute|mouseVirtualDesk, int(x), int(y), 0)})
	case "down", "up":
		down := ev.Kind == "down"
		flags := uint32(mouseAbsolute | mouseVirtualDesk)
		btnFlags := mouseButtonFlags(ev.Button, down)
		x, y := normToVirtual(ev.X, ev.Y)
		list := []winInput{
			makeMouse(mouseMove|flags, int(x), int(y), 0),
			makeMouse(btnFlags|flags, int(x), int(y), 0),
		}
		sendInputs(list)
		inputMu.Lock()
		if down {
			pressedButton[ev.Button] = true
		} else {
			delete(pressedButton, ev.Button)
		}
		inputMu.Unlock()
	case "wheel":
		d := ev.Delta
		if d == 0 {
			return
		}
		// Windows 滚轮以 120 为一格，正值向上（远离用户）
		sendInputs([]winInput{makeMouse(mouseWheel, 0, 0, int32(d))})
	case "key":
		vk := ev.VK
		if vk <= 0 || vk > 254 {
			return
		}
		virtualKey := uint16(vk)
		scan, _, _ := procMapVirtualKey.Call(uintptr(virtualKey), 0)
		flags := uint32(0)
		if ev.Extended {
			flags |= keyEventExtended
		}
		if !ev.Down {
			flags |= keyEventUp
		}
		sendInputs([]winInput{makeKey(virtualKey, uint16(scan), flags)})

		inputMu.Lock()
		if ev.Down {
			pressedKeys[virtualKey] = ev.Extended
		} else {
			delete(pressedKeys, virtualKey)
		}
		inputMu.Unlock()
	case "text":
		typeUnicodeText(ev.Text)
	case "release":
		// 操控权转移 / 观看者离开：把之前按下的键鼠全部抬起，避免对方「卡键」
		releaseAllInput()
	}
}

// typeUnicodeText 用 KEYEVENTF_UNICODE 直接输入字符：绕过键盘布局与输入法，
// 中文、日文、emoji 等都能原样落到被控端的当前焦点窗口。
func typeUnicodeText(text string) {
	runes := []rune(text)
	if len(runes) > 64 {
		runes = runes[:64]
	}
	units := utf16.Encode(runes)
	list := make([]winInput, 0, len(units)*2)
	for _, u := range units {
		list = append(list,
			makeKey(0, u, keyEventUnicode),
			makeKey(0, u, keyEventUnicode|keyEventUp),
		)
	}
	sendInputs(list)
}

// releaseAllInput 连接结束 / 停止桌面时释放所有按下的键与鼠标，
// 否则被控端会出现「Ctrl 一直按着」这类卡键现象。
func releaseAllInput() {
	inputMu.Lock()
	keys := make(map[uint16]bool, len(pressedKeys))
	for vk, ext := range pressedKeys {
		keys[vk] = ext
	}
	buttons := make([]int, 0, len(pressedButton))
	for b := range pressedButton {
		buttons = append(buttons, b)
	}
	pressedKeys = map[uint16]bool{}
	pressedButton = map[int]bool{}
	inputMu.Unlock()

	for vk, ext := range keys {
		scan, _, _ := procMapVirtualKey.Call(uintptr(vk), 0)
		flags := uint32(keyEventUp)
		if ext {
			flags |= keyEventExtended
		}
		sendInputs([]winInput{makeKey(vk, uint16(scan), flags)})
	}
	for _, b := range buttons {
		sendInputs([]winInput{makeMouse(mouseButtonFlags(b, false), 0, 0, 0)})
	}
}

// procMapVirtualKey 放在这里而不是 screen_windows.go：输入注入依赖它。
var procMapVirtualKey = user32.NewProc("MapVirtualKeyW")
