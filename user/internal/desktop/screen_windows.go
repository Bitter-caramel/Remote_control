//go:build windows

package desktop

// Windows 抓屏：GDI 抓整个虚拟桌面并直接缩放（StretchBlt + HALFTONE），
// 然后转 RGBA、JPEG 编码。用 GDI 而不是 DXGI：无需 COM、纯 syscall、
// 在远程会话/无显卡加速的环境里同样可用；代价是帧率与画质略逊于硬件采集。

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"sync"
	"syscall"
	"unsafe"
)

var (
	user32 = syscall.NewLazyDLL("user32.dll")
	gdi32  = syscall.NewLazyDLL("gdi32.dll")

	procSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetDC                         = user32.NewProc("GetDC")
	procReleaseDC                     = user32.NewProc("ReleaseDC")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procGetCursorInfo                 = user32.NewProc("GetCursorInfo")
	procDrawIconEx                    = user32.NewProc("DrawIconEx")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procStretchBlt         = gdi32.NewProc("StretchBlt")
	procSetStretchBltMode  = gdi32.NewProc("SetStretchBltMode")
	procSetBrushOrgEx      = gdi32.NewProc("SetBrushOrgEx")
)

const (
	smCXScreen        = 0
	smCYScreen        = 1
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	srcCopy     = 0x00CC0020
	captureBlt  = 0x40000000
	halftone    = 4
	dibRGBColor = 0
	biRGB       = 0
	cursorShown = 0x00000001
	diNormal    = 0x0003
)

// dpiOnce 每进程只声明一次 DPI 感知：不声明时高 DPI 下 GetSystemMetrics
// 返回逻辑像素，抓到的画面会被系统拉伸变模糊。
var dpiOnce sync.Once

func enableDPIAwareness() {
	dpiOnce.Do(func() {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4
		if r, _, _ := procSetProcessDpiAwarenessContext.Call(^uintptr(3)); r != 0 {
			return
		}
		procSetProcessDPIAware.Call()
	})
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]uint32
}

type cursorInfo struct {
	Size   uint32
	Flags  uint32
	Cursor uintptr
	X      int32
	Y      int32
}

func getSystemMetrics(idx int) int {
	r, _, _ := procGetSystemMetrics.Call(uintptr(idx))
	return int(int32(r))
}

// gdiCapturer 复用同一块 DIB 与 RGBA 缓冲，避免每帧分配数 MB 内存。
type gdiCapturer struct {
	srcDC  uintptr
	memDC  uintptr
	bmp    uintptr
	oldObj uintptr
	bits   unsafe.Pointer

	vx, vy, vw, vh int // 虚拟桌面在屏幕坐标系中的范围
	w, h           int // 输出帧尺寸

	img *image.RGBA
	buf bytes.Buffer

	quality  int
	lastHash uint64
	hasLast  bool
}

func newScreenCapturer(o Options) (capturer, error) {
	enableDPIAwareness()

	// 虚拟桌面（所有显示器）：用于把「抓屏区域内的坐标」换算成 SendInput
	// 的绝对坐标。实际抓取只取主显示器——多屏并排如果整体缩放，
	// 画面会变成超宽细条，文字小到无法操作。
	vx := getSystemMetrics(smXVirtualScreen)
	vy := getSystemMetrics(smYVirtualScreen)
	vw := getSystemMetrics(smCXVirtualScreen)
	vh := getSystemMetrics(smCYVirtualScreen)
	if vw <= 0 || vh <= 0 {
		vx, vy = 0, 0
		vw = getSystemMetrics(smCXScreen)
		vh = getSystemMetrics(smCYScreen)
	}

	pw := getSystemMetrics(smCXScreen)
	ph := getSystemMetrics(smCYScreen)
	if pw <= 0 || ph <= 0 {
		pw, ph = vw, vh
	}
	if pw <= 0 || ph <= 0 {
		return nil, errors.New("无法获取屏幕尺寸")
	}

	w := o.Width
	if w < minWidth {
		w = DefaultWidth
	}
	if w > maxWidth {
		w = maxWidth
	}
	h := w * ph / pw
	if h < 2 {
		h = 2
	}

	srcDC, _, _ := procGetDC.Call(0)
	if srcDC == 0 {
		return nil, errors.New("GetDC 失败")
	}
	memDC, _, _ := procCreateCompatibleDC.Call(srcDC)
	if memDC == 0 {
		procReleaseDC.Call(0, srcDC)
		return nil, errors.New("CreateCompatibleDC 失败")
	}

	bi := bitmapInfo{}
	bi.Header.Size = uint32(unsafe.Sizeof(bi.Header))
	bi.Header.Width = int32(w)
	bi.Header.Height = -int32(h) // 负高度 = 自上而下，内存顺序与 image.RGBA 一致
	bi.Header.Planes = 1
	bi.Header.BitCount = 32
	bi.Header.Compression = biRGB

	var bits unsafe.Pointer
	bmp, _, _ := procCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColor,
		uintptr(unsafe.Pointer(&bits)),
		0, 0,
	)
	if bmp == 0 || bits == nil {
		procDeleteDC.Call(memDC)
		procReleaseDC.Call(0, srcDC)
		return nil, errors.New("CreateDIBSection 失败")
	}
	oldObj, _, _ := procSelectObject.Call(memDC, bmp)
	// HALFTONE 让缩放后的文字/图标比默认的 COLORONCOLOR 平滑；
	// SetBrushOrgEx 必须在设置 HALFTONE 之后调用，否则画刷起点错位。
	procSetStretchBltMode.Call(memDC, halftone)
	procSetBrushOrgEx.Call(memDC, 0, 0, 0)

	// 告诉键鼠注入：画面覆盖主显示器，坐标需要先映射回虚拟桌面
	setCaptureRegion(captureRegion{
		srcX: 0, srcY: 0, srcW: pw, srcH: ph,
		virtX: vx, virtY: vy, virtW: vw, virtH: vh,
	})

	return &gdiCapturer{
		srcDC:   srcDC,
		memDC:   memDC,
		bmp:     bmp,
		oldObj:  oldObj,
		bits:    bits,
		vx:      0,
		vy:      0,
		vw:      pw,
		vh:      ph,
		w:       w,
		h:       h,
		img:     image.NewRGBA(image.Rect(0, 0, w, h)),
		quality: o.Quality,
	}, nil
}

// Grab 抓一帧：先缩放绘制到 DIB，再叠加鼠标指针，最后按变化检测决定是否编码。
func (c *gdiCapturer) Grab() ([]byte, int, int, bool, error) {
	r, _, _ := procStretchBlt.Call(
		c.memDC, 0, 0, uintptr(c.w), uintptr(c.h),
		c.srcDC, uintptr(c.vx), uintptr(c.vy), uintptr(c.vw), uintptr(c.vh),
		srcCopy|captureBlt,
	)
	if r == 0 {
		return nil, 0, 0, false, errors.New("抓屏失败（StretchBlt）")
	}
	c.drawCursor()

	raw := unsafe.Slice((*byte)(c.bits), c.w*c.h*4)
	h := hashBytes(raw)
	if c.hasLast && h == c.lastHash {
		return nil, c.w, c.h, false, nil
	}
	c.lastHash = h
	c.hasLast = true

	// BGRA（DIB）→ RGBA（image.RGBA）；JPEG 不关心 alpha，固定写 255。
	pix := c.img.Pix
	for i, j := 0, 0; i < len(pix); i, j = i+4, j+4 {
		pix[i] = raw[j+2]
		pix[i+1] = raw[j+1]
		pix[i+2] = raw[j]
		pix[i+3] = 0xFF
	}

	c.buf.Reset()
	if err := jpeg.Encode(&c.buf, c.img, &jpeg.Options{Quality: c.quality}); err != nil {
		return nil, 0, 0, false, err
	}
	return c.buf.Bytes(), c.w, c.h, true, nil
}

// drawCursor 把鼠标指针画到缩放后的画面上：GDI 抓屏默认不含指针，
// 不补这一步远程操作时会「看不见鼠标」。
func (c *gdiCapturer) drawCursor() {
	var ci cursorInfo
	ci.Size = uint32(unsafe.Sizeof(ci))
	r, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci)))
	if r == 0 || ci.Flags&cursorShown == 0 || ci.Cursor == 0 {
		return
	}
	x := (int(ci.X) - c.vx) * c.w / c.vw
	y := (int(ci.Y) - c.vy) * c.h / c.vh
	procDrawIconEx.Call(c.memDC, uintptr(x), uintptr(y), ci.Cursor, 0, 0, 0, 0, diNormal)
}

func (c *gdiCapturer) Close() {
	if c.memDC != 0 && c.oldObj != 0 {
		procSelectObject.Call(c.memDC, c.oldObj)
	}
	if c.bmp != 0 {
		procDeleteObject.Call(c.bmp)
	}
	if c.memDC != 0 {
		procDeleteDC.Call(c.memDC)
	}
	if c.srcDC != 0 {
		procReleaseDC.Call(0, c.srcDC)
	}
}

// hashBytes 采样哈希：每 17 字节取 1 个，足够判断画面是否变化，
// 又比逐字节遍历整帧（3.7MB）快一个数量级。
func hashBytes(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(b); i += 17 {
		h ^= uint64(b[i])
		h *= prime64
	}
	return h
}
