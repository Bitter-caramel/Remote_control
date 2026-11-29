// Package protocol 定义协助者端与用户端共用的消息协议。
// 两端通信全部使用该统一结构（JSON 编码），避免两边各写一份对不上。
package protocol

import (
	"encoding/base64"
	"time"
)

// 消息类型常量
const (
	TypeRegister    = "register"     // 用户端→服务端：身份注册（首次上线 userID 为空，由服务端分配）
	TypeRegisterAck = "register_ack" // 服务端→用户端：确认/分配 userID
	TypeInput       = "input"        // 服务端→用户端：键盘输入的原始字节（写入远端交互终端）
	TypeOutput      = "output"       // 用户端→服务端：交互终端输出的原始字节
	TypeResize      = "resize"       // 服务端→用户端：终端窗口尺寸变化
	TypeHeartbeat   = "heartbeat"    // 用户端→服务端：心跳（只用于检测连接，不写任何日志）
	TypeBye         = "bye"          // 用户端→服务端：主动下线通知；IPC→终端窗口：机器已下线

	TypeExec       = "exec"        // 服务端→用户端：执行一条一次性命令（与交互终端互不干扰），Data=命令文本
	TypeExecResult = "exec_result" // 用户端→服务端：一次性命令的输出（base64）与退出码

	// 文件传输：投放（helper→user 把文件写到被控端）与下载（helper←user 从被控端读文件）。
	// 分片传输，Data 承载每片字节（base64），FileID 关联一段传输会话。
	TypeFilePut      = "file_put"       // helper→user：投放一片文件数据（首片 ChunkSeq=0 带 Path/FileTotal/ChunkSize，末片 ChunkLast）
	TypeFilePutAck   = "file_put_ack"   // user→helper：该片确认/最终结果（Err 空=成功，Path 为最终写入路径）
	TypeFileGet      = "file_get"       // helper→user：请求下载（首片 ChunkSeq=0 带 Path；后续 ChunkSeq=N 请求下一片）
	TypeFileGetChunk = "file_get_chunk" // user→helper：一片文件数据（末片 ChunkLast；Err 表示读取出错）

	// 远程桌面：逐帧 JPEG 画面 + PCM 声音 + 鼠标键盘注入。
	// 画面与声音的 Data 同样用 Base64 承载（JPEG 字节 / int16 LE 交错 PCM），
	// 保证二进制安全；helper 转给浏览器时改走 WebSocket 二进制帧，不再二次编码。
	TypeRDStart      = "rd_start"       // 服务端→用户端：开始/重配抓屏（RDWidth/RDFPS/RDQuality/RDMonitor）
	TypeRDStop       = "rd_stop"        // 服务端→用户端：停止抓屏
	TypeRDFrame      = "rd_frame"       // 用户端→服务端：一帧 JPEG（RDWidth/RDHeight/RDSeq）
	TypeRDStatus     = "rd_status"      // 用户端→服务端：抓屏状态/统计（Err 非空为错误；RDFPS/RDKBps）
	TypeRDAudioStart = "rd_audio_start" // 服务端→用户端：开始采集系统声音（WASAPI 环回）
	TypeRDAudioStop  = "rd_audio_stop"  // 服务端→用户端：停止采集
	TypeRDAudio      = "rd_audio"       // 用户端→服务端：一段 PCM（RDSampleRate/RDChannels/RDSeq）
	TypeRDInput      = "rd_input"       // 服务端→用户端：鼠标键盘事件（RDInput）

	// 操作上下文（Ctx）：一个用户在一台 bot 上的一条独立操作线，对应被控端一个独立 shell 进程。
	// 授权本身不进协议（属于服务端权限数据），这里只负责把终端流按 CtxID 分流。
	TypeCtxOpen   = "ctx_open"    // 服务端→用户端：开启/复用一条上下文（CtxID、Cols、Rows）
	TypeCtxOpened = "ctx_opened"  // 用户端→服务端：上下文就绪（CtxID；Err 非空表示失败）
	TypeCtxClosed = "ctx_closed"  // 用户端→服务端：该上下文的 shell 已终止
	TypeCtxSegEnd = "ctx_seg_end" // 用户端→服务端：一段操作结束（CtxID、Seq），观看者据此同步

	TypeAttach    = "attach"     // 终端窗口→主程序(本地IPC)：请求接入某 bot（UserID=botID, Data=令牌）
	TypeAttachAck = "attach_ack" // 主程序→终端窗口：接入结果（Data="ok" 或错误原因）

	TypeCLIHello    = "cli_hello" // CLI/Agent→主程序：本地 CLI 握手（Data=令牌）
	TypeCLIHelloAck = "cli_hello_ack"
	TypeCLIList     = "cli_list"     // CLI→主程序：查询在线 bot 列表
	TypeCLIListAck  = "cli_list_ack" // 主程序→CLI：Data=JSON 数组
	TypeCLIExec     = "cli_exec"     // CLI→主程序：请求在某 bot 执行命令（UserID=botID, Data=命令）
	TypeCLIResult   = "cli_result"   // 主程序→CLI：执行结果（Data=输出(base64)、ExitCode、MsgID）
	TypeCLIError    = "cli_error"    // 主程序→CLI：请求级错误（Data=错误信息）
)

// HeartbeatInterval 用户端发送心跳的间隔
const HeartbeatInterval = 5 * time.Second

// HeartbeatPeriod 服务端心跳检测周期
const HeartbeatPeriod = 10 * time.Second

// MaxMissed 允许连续丢失心跳的周期数。
// 需求：1 个周期没收到 → 指针进缓存区列表继续等待；3 个周期没收到 → 销毁协程，机器下线。
const MaxMissed = 3

// DefaultExecTimeoutSec 一次性命令默认超时（秒）
const DefaultExecTimeoutSec = 120

// MaxExecTimeoutSec 一次性命令允许的最大超时（秒）
const MaxExecTimeoutSec = 600

// DefaultFileChunkSize 文件传输默认分片大小（字节）
const DefaultFileChunkSize = 32 * 1024

// Message 两端通信的统一消息结构。
// 终端是原始字节流（含 ANSI 控制序列，且可能在 UTF-8 多字节字符中间分包），
// 所以 input/output 的 Data 一律使用 base64 承载，保证二进制安全、不被 JSON 损坏。
// exec 通道的命令/输出同样使用 base64，统一处理且避免编码问题。
type Message struct {
	Type     string `json:"type"`
	UserID   string `json:"userID,omitempty"`   // botID / userID / 目标 botID
	Data     string `json:"data,omitempty"`     // 终端字节流、命令文本或输出（均 base64）
	MsgID    string `json:"msgID,omitempty"`    // exec/cli 请求关联 ID
	ExitCode int    `json:"exitCode,omitempty"` // exec_result：命令退出码（-1=超时/启动失败）
	Timeout  int    `json:"timeout,omitempty"`  // exec/cli：超时秒数
	Cols     int    `json:"cols,omitempty"`     // resize：列数
	Rows     int    `json:"rows,omitempty"`     // resize：行数
	OS       string `json:"os,omitempty"`       // register：被控机系统信息（如 windows/amd64 (10.0.26200)）
	Name     string `json:"name,omitempty"`     // register：被控机自定义名称（用户在 config.json 里填写）
	Token    string `json:"token,omitempty"`    // register/register_ack：机器注册令牌（首次上线由服务端下发并保存）

	CtxID string `json:"ctxID,omitempty"` // 操作上下文 ID：终端类消息（input/output/resize/open…）必备
	Seq   int    `json:"seq,omitempty"`   // ctx_seg_end：段序号；ctx_open：新建 shell 的起始段序号（续接历史，跨重启不回绕）
	Mode  string `json:"mode,omitempty"`  // 授权模式：watch（只读观看）| operate（可接续操作）
	Err   string `json:"err,omitempty"`   // ctx_opened / 文件传输：出错原因
	Cwd   string `json:"cwd,omitempty"`   // ctx_open：新建 shell 的初始工作目录（bot 重启后恢复现场）

	FileID    string `json:"fileID,omitempty"`    // 文件传输会话 ID
	Path      string `json:"path,omitempty"`      // 投放目标路径 / 下载源路径（相对路径按被控端工作目录解析）
	FileTotal int64  `json:"fileTotal,omitempty"` // 文件总字节数（首片告知，可省略）
	ChunkSize int    `json:"chunkSize,omitempty"` // 分片大小（首片告知）
	ChunkSeq  int    `json:"chunkSeq,omitempty"`  // 分片序号（0 起）
	ChunkLast bool   `json:"chunkLast,omitempty"` // 是否最后一片

	// 远程桌面字段（画面 / 声音 / 输入）
	RDWidth      int      `json:"rdWidth,omitempty"`      // 抓屏目标宽度（rd_start）/ 实际帧宽（rd_frame）
	RDHeight     int      `json:"rdHeight,omitempty"`     // 实际帧高
	RDFPS        int      `json:"rdFPS,omitempty"`        // 目标帧率 / 实测帧率
	RDQuality    int      `json:"rdQuality,omitempty"`    // JPEG 质量（30-90）
	RDMonitor    int      `json:"rdMonitor,omitempty"`    // 显示器序号（0=整个虚拟桌面）
	RDSeq        int64    `json:"rdSeq,omitempty"`        // 帧 / 音频段序号
	RDKBps       int      `json:"rdKBps,omitempty"`       // 最近一秒发送码率（KB/s）
	RDSampleRate int      `json:"rdSampleRate,omitempty"` // 音频采样率
	RDChannels   int      `json:"rdChannels,omitempty"`   // 音频声道数
	RDInput      *RDInput `json:"rdInput,omitempty"`      // 鼠标键盘事件
}

// RDInput 远程桌面的鼠标键盘事件。
// X/Y 是相对整个虚拟桌面（即抓屏范围）的归一化坐标，范围 0..65535，
// 被控端用 MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK 直接映射，无需知道真实分辨率。
type RDInput struct {
	Kind     string `json:"kind"`               // move | down | up | wheel | key | text
	X        int    `json:"x,omitempty"`        // move/down/up：0..65535
	Y        int    `json:"y,omitempty"`        //
	Button   int    `json:"button,omitempty"`   // 0 左键 1 中键 2 右键
	Delta    int    `json:"delta,omitempty"`    // 滚轮增量（±120 的倍数，正数向上）
	VK       int    `json:"vk,omitempty"`       // Windows 虚拟键码
	Extended bool   `json:"extended,omitempty"` // 是否为扩展键（方向键 / 小键盘 / Right Ctrl 等）
	Down     bool   `json:"down,omitempty"`     // key：按下 / 抬起
	Text     string `json:"text,omitempty"`     // text：要输入的 Unicode 文本（支持中文等非 ASCII）
}

// EncodeB64 把原始字节编码进消息字段
func EncodeB64(p []byte) string { return base64.StdEncoding.EncodeToString(p) }

// DecodeB64 还原消息字段中的原始字节
func DecodeB64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }
