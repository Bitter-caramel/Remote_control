//go:build windows

package desktop

// Windows 系统声音采集：WASAPI 环回（Loopback）。
//
// 为什么不用麦克风：远程桌面要传的是「被控机正在播放的声音」，
// 环回模式抓的是默认播放设备的混音输出，不需要用户装虚拟声卡。
// 纯 syscall 调 COM（ole32 + IMMDeviceEnumerator/IAudioClient），
// 不引入 cgo，保持 CGO_ENABLED=0 的交叉编译约束。
//
// 输出统一为 int16 LE 交错 PCM，浏览器用 AudioWorklet 直接播放，无需解码器。

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"remoteassist-user/protocol"
)

var (
	ole32 = syscall.NewLazyDLL("ole32.dll")

	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoCreateInstance = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
)

// guid 对应 Windows 的 GUID 结构
type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	clsidMMDeviceEnumerator = guid{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = guid{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = guid{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = guid{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

const (
	clsctxAll           = 0x17
	audioRender         = 0          // eRender
	audioConsoleRole    = 0          // eConsole
	audioSharedMode     = 0          // AUDCLNT_SHAREMODE_SHARED
	audioFlagLoopback   = 0x00020000 // AUDCLNT_STREAMFLAGS_LOOPBACK
	audioBufferDuration = 10_000_000 // 1 秒（100ns 单位）
	audioSilentPacket   = 0x00000002 // AUDCLNT_BUFFERFLAGS_SILENT
	targetPCMFrames     = 1920       // 40ms @48k，兼顾延迟与消息开销
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

// comCall 调一个 COM 接口方法：从 vtable 按索引取函数指针（0-2 是 IUnknown）。
func comCall(obj unsafe.Pointer, index int, args ...uintptr) (uintptr, error) {
	if obj == nil {
		return 0, errors.New("COM 对象为空")
	}
	vtbl := *(*unsafe.Pointer)(obj)
	method := *(*uintptr)(unsafe.Add(vtbl, uintptr(index)*unsafe.Sizeof(uintptr(0))))
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, uintptr(obj))
	all = append(all, args...)
	r, _, _ := syscall.SyscallN(method, all...)
	if int32(r) < 0 {
		return r, fmt.Errorf("HRESULT 0x%08X", uint32(r))
	}
	return r, nil
}

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		_, _ = comCall(obj, 2) // Release
	}
}

// captureAudioLoop 采集系统声音直到 stop 关闭；返回错误表示该机器无法采集。
func captureAudioLoop(s Sender, stop <-chan struct{}) error {
	// COM 接口与创建它的线程绑定；锁一个专用线程并在其中完成全部调用。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if hr, _, _ := procCoInitializeEx.Call(0, 0 /*COINIT_MULTITHREADED*/); int32(hr) < 0 {
		return fmt.Errorf("CoInitializeEx 失败: 0x%08X", uint32(hr))
	}
	defer procCoUninitialize.Call()

	var enum unsafe.Pointer
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
		0,
		clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
		uintptr(unsafe.Pointer(&enum)),
	)
	if hr != 0 || enum == nil {
		return fmt.Errorf("创建设备枚举器失败: 0x%08X", uint32(hr))
	}
	defer comRelease(enum)

	// 默认播放设备（环回采集的就是它的混音）
	var device unsafe.Pointer
	if _, err := comCall(enum, 4, audioRender, audioConsoleRole,
		uintptr(unsafe.Pointer(&device))); err != nil {
		return fmt.Errorf("获取默认播放设备失败: %w", err)
	}
	if device == nil {
		return errors.New("没有可用的播放设备")
	}
	defer comRelease(device)

	var client unsafe.Pointer
	if _, err := comCall(device, 3,
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		clsctxAll, 0,
		uintptr(unsafe.Pointer(&client))); err != nil {
		return fmt.Errorf("创建音频客户端失败: %w", err)
	}
	defer comRelease(client)

	var fmtPtr unsafe.Pointer
	if _, err := comCall(client, 8, uintptr(unsafe.Pointer(&fmtPtr))); err != nil {
		return fmt.Errorf("读取混音格式失败: %w", err)
	}
	if fmtPtr == nil {
		return errors.New("混音格式为空")
	}
	defer procCoTaskMemFree.Call(uintptr(fmtPtr))

	wf := (*waveFormatEx)(fmtPtr)
	rate := int(wf.SamplesPerSec)
	channels := int(wf.Channels)
	bits := int(wf.BitsPerSample)
	if rate <= 0 || channels <= 0 || bits <= 0 || wf.BlockAlign == 0 {
		return errors.New("无法识别的混音格式")
	}
	isFloat := wf.FormatTag == 3
	if wf.FormatTag == 0xFFFE { // WAVEFORMATEXTENSIBLE：子格式 GUID 在偏移 24
		sub := (*guid)(unsafe.Add(fmtPtr, 24))
		switch sub.Data1 {
		case 1:
			isFloat = false
		case 3:
			isFloat = true
		default:
			return fmt.Errorf("不支持的音频子格式 0x%08X", sub.Data1)
		}
	}

	// 共享模式 + 环回：格式必须与设备混音格式完全一致
	if _, err := comCall(client, 3,
		audioSharedMode, audioFlagLoopback,
		audioBufferDuration, 0,
		uintptr(fmtPtr), 0); err != nil {
		return fmt.Errorf("初始化音频客户端失败: %w", err)
	}

	var capture unsafe.Pointer
	if _, err := comCall(client, 14,
		uintptr(unsafe.Pointer(&iidIAudioCaptureClient)),
		uintptr(unsafe.Pointer(&capture))); err != nil {
		return fmt.Errorf("获取采集接口失败: %w", err)
	}
	if capture == nil {
		return errors.New("采集接口为空")
	}
	defer comRelease(capture)

	if _, err := comCall(client, 10); err != nil { // Start
		return fmt.Errorf("启动音频采集失败: %w", err)
	}
	defer comCall(client, 11) // Stop

	pcm := make([]int16, 0, targetPCMFrames*2)
	var seq int64
	var lastFlush = time.Now()

	flush := func() error {
		if len(pcm) == 0 {
			return nil
		}
		seq++
		raw := make([]byte, len(pcm)*2)
		for i, v := range pcm {
			binary.LittleEndian.PutUint16(raw[i*2:], uint16(v))
		}
		err := s.Send(&protocol.Message{
			Type:         protocol.TypeRDAudio,
			Data:         protocol.EncodeB64(raw),
			RDSampleRate: rate,
			RDChannels:   2,
			RDSeq:        seq,
		})
		pcm = pcm[:0]
		lastFlush = time.Now()
		return err
	}

	for {
		select {
		case <-stop:
			_ = flush()
			return nil
		default:
		}

		var packet uint32
		if _, err := comCall(capture, 5, uintptr(unsafe.Pointer(&packet))); err != nil {
			return fmt.Errorf("读取音频包长度失败: %w", err)
		}
		for packet > 0 {
			var data *byte
			var frames, flags uint32
			if _, err := comCall(capture, 3,
				uintptr(unsafe.Pointer(&data)),
				uintptr(unsafe.Pointer(&frames)),
				uintptr(unsafe.Pointer(&flags)),
				0, 0); err != nil {
				return fmt.Errorf("读取音频数据失败: %w", err)
			}
			if flags&audioSilentPacket == 0 && frames > 0 && data != nil {
				pcm = appendPCM(pcm, data, int(frames), channels, bits, isFloat)
			}
			if _, err := comCall(capture, 4, uintptr(frames)); err != nil { // ReleaseBuffer
				return fmt.Errorf("释放音频包失败: %w", err)
			}
			if _, err := comCall(capture, 5, uintptr(unsafe.Pointer(&packet))); err != nil {
				return fmt.Errorf("读取音频包长度失败: %w", err)
			}
		}

		// 攒够 40ms 就发；长时间静音也把残余数据冲出去，避免尾音丢失
		if len(pcm) >= targetPCMFrames*2 || (len(pcm) > 0 && time.Since(lastFlush) > 100*time.Millisecond) {
			if err := flush(); err != nil {
				return err
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// appendPCM 把设备原始数据转成 int16 立体声交错 PCM。
// 多声道只取前两路（远程协助场景足够），单声道复制成左右两路。
func appendPCM(dst []int16, data *byte, frames, channels, bits int, isFloat bool) []int16 {
	if frames <= 0 || channels <= 0 {
		return dst
	}
	switch {
	case isFloat && bits == 32:
		src := unsafe.Slice((*float32)(unsafe.Pointer(data)), frames*channels)
		for i := 0; i < frames; i++ {
			l := f32ToI16(src[i*channels])
			r := l
			if channels > 1 {
				r = f32ToI16(src[i*channels+1])
			}
			dst = append(dst, l, r)
		}
	case bits == 16:
		src := unsafe.Slice((*int16)(unsafe.Pointer(data)), frames*channels)
		for i := 0; i < frames; i++ {
			l := src[i*channels]
			r := l
			if channels > 1 {
				r = src[i*channels+1]
			}
			dst = append(dst, l, r)
		}
	case bits == 32:
		src := unsafe.Slice((*int32)(unsafe.Pointer(data)), frames*channels)
		for i := 0; i < frames; i++ {
			l := int16(src[i*channels] >> 16)
			r := l
			if channels > 1 {
				r = int16(src[i*channels+1] >> 16)
			}
			dst = append(dst, l, r)
		}
	case bits == 8:
		src := unsafe.Slice((*uint8)(unsafe.Pointer(data)), frames*channels)
		for i := 0; i < frames; i++ {
			l := (int16(src[i*channels]) - 128) << 8
			r := l
			if channels > 1 {
				r = (int16(src[i*channels+1]) - 128) << 8
			}
			dst = append(dst, l, r)
		}
	}
	return dst
}

func f32ToI16(f float32) int16 {
	if f >= 1 {
		return 32767
	}
	if f <= -1 {
		return -32768
	}
	return int16(f * 32767)
}
