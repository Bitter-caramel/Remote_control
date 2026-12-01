package app

// app：协助者服务端的启动装配（bootstrap）。
// 只负责按顺序拉起各模块并把它们接到一起，
// 具体能力分散在各子包：
//
//	core    在线机器状态（BOT / Manager / 心跳 / exec 等待）
//	uplink  被控端（user）连入侧监听
//	ipc     本机接入：终端窗口(/attach) 与 CLI(/cli)
//	panel   前台 DOS 命令面板
//	term    控制台原始模式（跨平台）
//	webui   Web 控制台（浏览器终端）
//	store   本地数据库（账号/权限/机器等级/会话/审计）
//	auth    登录鉴权（口令慢哈希、会话令牌、角色门禁）

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"remoteassist-helper/internal/auth"
	"remoteassist-helper/internal/core"
	"remoteassist-helper/internal/ipc"
	"remoteassist-helper/internal/panel"
	"remoteassist-helper/internal/store"
	"remoteassist-helper/internal/term"
	"remoteassist-helper/internal/uplink"
	"remoteassist-helper/internal/webui"
	"remoteassist-helper/logx"
)

// 服务端固定配置（路径均相对「运行数据目录」，见 homeDir）
const (
	ListenAddr = ":8080"      // 对外监听端口（Web 控制台与用户端接入共用）
	LogDir     = "logs"       // 日志目录（program.log / bots.log / botlogs/<botID>.log）
	FilesDir   = "files"      // 聊天室文件目录（文件名即 file_id，仅登录用户可读）
	KeyFile    = "helper.key" // 令牌签名密钥文件名（权限 0600）
)

// homeDir 运行数据根目录：默认是 helper.exe 所在目录，可用环境变量 RA_HOME 覆盖。
// 固定按 exe 位置解析，双击、计划任务、从任意目录启动都会落到同一份 logs/ 与 files/；
// 早先用相对路径时会随工作目录漂移，换个目录启动就看不到旧的聊天图片了。
func homeDir() string {
	if v := os.Getenv("RA_HOME"); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe)
}

// Run 协助者服务端主入口（由 cmd/helper 调用）
func Run() {
	// 终端窗口模式（由主面板 `bot [ID]` 弹新窗口拉起），提前拦截 flag，
	// 不初始化任何监听和日志
	if len(os.Args) >= 2 && os.Args[1] == "-attach" {
		os.Exit(ipc.RunAttachMode())
	}
	// CLI/Agent 模式：脚本化查询/执行，连接到正在运行的主程序
	if len(os.Args) >= 2 && os.Args[1] == "-cli" {
		os.Exit(ipc.RunCLIMode())
	}
	flag.Parse()

	// 控制台切到 UTF-8，保证 bot 回显中的中文在传统 cmd 窗口也能正常显示
	term.EnableUTF8Console()

	// 运行数据目录：固定按 exe 所在目录算，避免「从不同目录启动 → logs/files 分裂」。
	// 用 RA_HOME 可以显式指定（开发时 go run 到临时目录，或想集中存放到别处）。
	dataDir := homeDir()
	logDir := filepath.Join(dataDir, LogDir)
	filesDir := filepath.Join(dataDir, FilesDir)

	// 初始化三类日志
	prog, err := logx.NewProgramLog(logDir)
	if err != nil {
		fmt.Println("初始化 programlog 失败:", err)
		return
	}
	defer prog.Close()
	botslog := logx.NewBotsLog(logDir)

	// PostgreSQL：账号与权限、机器等级、登录会话、审计、聊天室。
	// 连接串用环境变量 RA_PG_DSN 覆盖，默认连本机 docker 容器 ra-pg。
	st, err := store.Open(os.Getenv("RA_PG_DSN"))
	if err != nil {
		prog.Error("连接数据库失败: %v", err)
		fatalWait(`连接数据库失败：%v
请确认 PostgreSQL 已启动并已创建数据库（默认 %s），
需要换库时先设置环境变量再启动，例如 PowerShell 执行
    $env:RA_PG_DSN='postgres://用户:口令@127.0.0.1:5432/库名?sslmode=disable'; .\helper.exe`,
			err, store.DefaultDSN)
		return
	}
	defer st.Close()
	prog.Info("数据库已连接: %s", st.DSN())

	// 令牌签名密钥：首次启动自动生成，之后必须保持不变，
	// 否则所有已登录用户的令牌会立刻失效
	key, err := auth.LoadOrCreateKey(filepath.Join(logDir, KeyFile))
	if err != nil {
		prog.Error("加载签名密钥失败: %v", err)
		fatalWait("加载签名密钥失败：%v", err)
		return
	}
	authenticator := auth.New(st, key, auth.SessionTTL)

	// 全新部署（账号表为空）时创建初始管理员，默认口令 admin123
	if err := bootstrapAdmin(st, prog); err != nil {
		prog.Error("创建初始管理员失败: %v", err)
		fatalWait("创建初始管理员失败：%v", err)
		return
	}
	startSessionJanitor(st, prog)
	startChatJanitor(st, prog, filesDir)

	// bots 管理器（bots 列表 + 缓存区列表）
	m := core.NewManager(logDir, prog, botslog)

	// 本地 IPC：终端窗口与 CLI/Agent 通过它桥接到对应 bot
	ipcSrv, err := ipc.NewServer(m, logDir)
	if err != nil {
		prog.Error("启动本地终端接入服务失败: %v", err)
		fmt.Println("启动本地终端接入服务失败:", err)
		return
	}
	defer ipcSrv.Close()

	// 后台：心跳检测
	core.StartHeartbeatChecker(m, prog)

	// 后台：监听端口，接收用户端连接（TCP → WebSocket）
	// 可用环境变量 RA_LISTEN 覆盖监听地址，如 :18080
	listenAddr := ListenAddr
	if v := os.Getenv("RA_LISTEN"); v != "" {
		listenAddr = v
	}
	ln, err := uplink.NewListener(listenAddr)
	if err != nil {
		prog.Error("监听端口 %s 绑定失败: %v", listenAddr, err)
		fatalWait(`无法在 %s 启动监听：%v
可能原因：该端口已被其他程序占用（本机已有另一个 helper，或其它程序占用了 8080）。
解决办法（任选其一）：
  1) 关闭占用端口的程序（任务管理器查看，或命令：netstat -ano | findstr :8080）；
  2) 换端口启动：先设置环境变量再启动，例如 PowerShell 执行
        $env:RA_LISTEN=':18080'; .\helper.exe
     并把 user 端 config.json 的 server_addr 改成对应地址（如 127.0.0.1:18080）。`, listenAddr, err)
		return
	}

	// 一个端口两套服务：/ws 给被控端接入，其余路径是 Web 控制台（需登录）
	mux := http.NewServeMux()
	mux.Handle("/ws", uplink.Handler(m, prog, st))
	webui.Register(mux, m, prog, st, authenticator, filesDir)
	go uplink.Serve(ln, webui.SecurityHeaders(mux), prog)

	fmt.Printf("[%s] Web 控制台已就绪: http://<本机IP>%s/  （同网段设备用浏览器访问，需登录）\n",
		time.Now().Format("15:04:05"), ln.Addr().String())

	// 前台：DOS 控制面板（阻塞，直到输入 exit）
	panel.RunPanel(os.Stdin, os.Stdout, m, prog, botslog, ipcSrv)
}

// bootstrapAdmin 全新部署（账号表为空）时创建初始管理员。
// 默认口令固定为 admin123（不再随机），服务端只保存加盐哈希。
// 初始口令标记为「必须先改」：登录后除改口令外什么都做不了。
func bootstrapAdmin(st *store.Store, prog *logx.ProgramLog) error {
	n, err := st.CountUsers()
	if err != nil {
		return err
	}
	if n > 0 {
		// 老部署：admin 若还在用初始口令，同样要求先改，避免默认口令长期在线
		return requireDefaultPasswordChange(st, prog)
	}
	password := "admin123"
	hash, salt, iterations, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	u, err := st.CreateUser("admin", "管理员", hash, salt, iterations, store.RoleAdmin)
	if err != nil {
		return err
	}
	if err := st.SetMustChangePassword(u.ID, true); err != nil {
		return err
	}

	const line = "============================================================"
	fmt.Println(line)
	fmt.Println(" 首次启动：已创建初始管理员账号")
	fmt.Println("   账号: admin")
	fmt.Println("   口令: admin123")
	fmt.Println(" 首次登录必须先修改口令，改完才能使用控制台。")
	fmt.Println(line)
	prog.Info("已创建初始管理员账号 admin（初始口令 admin123，首次登录强制修改）")
	return nil
}

// requireDefaultPasswordChange 检查 admin 是否仍在使用初始口令；
// 是则打上强制改密标记（只改标记，不动口令与已登录会话）。
func requireDefaultPasswordChange(st *store.Store, prog *logx.ProgramLog) error {
	acct, err := st.AccountByUsername("admin")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if acct.MustChangePassword ||
		!auth.Verify("admin123", acct.Salt, acct.PasswordHash, acct.Iterations) {
		return nil
	}
	if err := st.SetMustChangePassword(acct.ID, true); err != nil {
		return err
	}
	prog.Info("admin 仍在使用初始口令，已要求登录后先修改口令")
	return nil
}

// startSessionJanitor 定期清理过期/已撤销的会话记录，避免表无限增长。
// 只删历史记录，不影响正在进行中的登录。
func startSessionJanitor(st *store.Store, prog *logx.ProgramLog) {
	const (
		interval = 6 * time.Hour
		keep     = 7 * 24 * time.Hour
	)
	go func() {
		for {
			time.Sleep(interval)
			if n, err := st.PruneSessions(time.Now(), keep); err != nil {
				prog.Error("清理过期会话失败: %v", err)
			} else if n > 0 {
				prog.Info("已清理 %d 条过期会话记录", n)
			}
		}
	}()
}

// startChatJanitor 定期清理聊天室历史，避免表无限增长。
// 只保留最新 chatKeep 条、且不超过 chatMaxAge，公告不做特殊保留（见 store.PruneChat）；
// 被清理的文件消息还要把磁盘上的文件一起删掉，否则 files 目录只增不减。
func startChatJanitor(st *store.Store, prog *logx.ProgramLog, filesDir string) {
	const (
		interval  = 6 * time.Hour
		keep      = 5000
		maxAge    = 90 * 24 * time.Hour
		firstWait = time.Minute
	)
	go func() {
		time.Sleep(firstWait)
		for {
			n, files, err := st.PruneChat(keep, maxAge)
			if err != nil {
				prog.Error("清理聊天室历史失败: %v", err)
			} else if n > 0 {
				prog.Info("已清理 %d 条聊天室历史消息", n)
			}
			for _, fid := range files {
				// 原图与缩略图缓存一起删
				for _, name := range []string{fid, fid + webui.ChatThumbSuffix} {
					if err := os.Remove(filepath.Join(filesDir, name)); err != nil && !os.IsNotExist(err) {
						prog.Error("删除聊天室文件 %s 失败: %v", name, err)
					}
				}
			}
			sweepChatFiles(st, prog, filesDir)
			time.Sleep(interval)
		}
	}()
}

// sweepChatFiles 清掉 files/ 里不再被任何消息引用的文件。
// 清理任务先删库再删盘，中间崩溃或 os.Remove 失败都会留下孤儿文件；
// 这里按「库里有记录」反查一次，把没主的老文件删掉。
// 只动 1 小时前的文件：上传是先写盘、再插消息，刚传完的可能还没落库。
func sweepChatFiles(st *store.Store, prog *logx.ProgramLog, filesDir string) {
	ids, err := st.ChatFileIDs()
	if err != nil {
		prog.Error("读取聊天室文件清单失败: %v", err)
		return
	}
	keep := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		keep[id] = struct{}{}
	}
	entries, err := os.ReadDir(filesDir)
	if err != nil {
		if !os.IsNotExist(err) {
			prog.Error("扫描聊天室文件目录失败: %v", err)
		}
		return
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasSuffix(name, ".part") {
			continue // 目录与上传中的临时文件不碰
		}
		// 缩略图缓存按原图 ID 归属：原图还在就保留，原图没了就一起清
		base := strings.TrimSuffix(name, webui.ChatThumbSuffix)
		if _, ok := keep[base]; ok {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < time.Hour {
			continue
		}
		if err := os.Remove(filepath.Join(filesDir, name)); err == nil {
			removed++
		}
	}
	if removed > 0 {
		prog.Info("已清理 %d 个无主聊天室文件", removed)
	}
}

// fatalWait 打印致命错误并等待回车再退出：
// 双击启动时窗口不会一闪而过，用户能看到原因；
// stdin 被重定向/管道时读到 EOF 立即返回，不会挂住自动化调用。
func fatalWait(format string, v ...any) {
	fmt.Println()
	fmt.Printf(format+"\n", v...)
	fmt.Println()
	fmt.Print("按回车键退出……")
	bufio.NewReader(os.Stdin).ReadString('\n')
}
