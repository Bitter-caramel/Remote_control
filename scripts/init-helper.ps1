<#
.SYNOPSIS
    RemoteAssist 协助者端（helper）一键自检 / 初始化脚本。

.DESCRIPTION
    按「能让 helper.exe 正常启动」的顺序逐项检查，能自动修的直接修，不能修的给出可复制的命令：
      1. Go 工具链（只有需要从源码编译时才必需）
      2. Docker（用于本地 PG 容器与建库，找不到 psql 时靠它执行 SQL）
      3. PostgreSQL 端口连通性
      4. 目标数据库是否存在（不存在则自动 CREATE DATABASE）
      5. 数据库结构版本（schema_version，未初始化会在首次启动时自动建表）
      6. 监听端口是否被占用（RA_LISTEN，默认 :8080）
      7. 运行数据目录是否可写（RA_HOME，默认 helper.exe 所在目录）
      8. bin\helper.exe 是否已编译（加 -Build 时自动编译）
    退出码：0 = 没有阻塞问题；1 = 存在阻塞启动的问题。

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts\init-helper.ps1

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts\init-helper.ps1 -Build

.EXAMPLE
    $env:RA_PG_DSN='postgres://ra:ra@127.0.0.1:5432/remoteassist?sslmode=disable'
    powershell -ExecutionPolicy Bypass -File scripts\init-helper.ps1
#>
param(
    # 覆盖连接串，默认取环境变量 RA_PG_DSN，再退回内置默认值
    [string]$Dsn = $env:RA_PG_DSN,
    # 缺少 bin\helper.exe 时自动编译
    [switch]$Build
)

$ErrorActionPreference = 'Continue'

# --------------------------------------------------------------------------
# 基础设置
# --------------------------------------------------------------------------
$script:Root       = Split-Path -Parent $PSScriptRoot
$script:TotalSteps = 8
$script:Warnings   = @()
$script:Fatal      = @()
$script:DefaultDsn = 'postgres://ra:ra@127.0.0.1:5432/remoteassist?sslmode=disable'
$script:DefaultListen = ':8080'
$script:Pg         = $null
$script:PsqlMode   = $null   # 'psql' | 'docker' | $null
$script:Container  = $null

function Write-Banner {
    Write-Host ''
    Write-Host '============================================================' -ForegroundColor Cyan
    Write-Host '   RemoteAssist :: 初始化自检（helper 协助者端）' -ForegroundColor Cyan
    Write-Host '============================================================' -ForegroundColor Cyan
    Write-Host ("   仓库根目录 : {0}" -f $script:Root) -ForegroundColor DarkGray
    Write-Host ("   时间       : {0}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss')) -ForegroundColor DarkGray
    Write-Host '------------------------------------------------------------' -ForegroundColor DarkGray
}

function Write-Step($index, $title) {
    Write-Host ("[{0}/{1}] {2}" -f $index, $script:TotalSteps, $title) -ForegroundColor White
}

function Write-Ok($msg) {
    Write-Host ("      [ 正常 ] {0}" -f $msg) -ForegroundColor Green
}

function Write-Note($msg) {
    Write-Host ("               {0}" -f $msg) -ForegroundColor DarkGray
}

function Write-Warn($msg) {
    Write-Host ("      [ 警告 ] {0}" -f $msg) -ForegroundColor Yellow
    $script:Warnings += $msg
}

function Write-Fail($msg) {
    Write-Host ("      [ 阻塞 ] {0}" -f $msg) -ForegroundColor Red
    $script:Fatal += $msg
}

# 解析 postgres://user:pass@host:port/db?sslmode=disable 形式的连接串
function Parse-PgDsn([string]$dsn) {
    $u = $null
    try { $u = [System.Uri]$dsn } catch { return $null }
    if ($null -eq $u -or -not $u.IsAbsoluteUri) { return $null }
    $user = $u.UserInfo
    $pass = ''
    if ($user -and $user.Contains(':')) {
        $parts = $user.Split(':', 2)
        $user = $parts[0]
        $pass = $parts[1]
    }
    $port = $u.Port
    if ($port -le 0) { $port = 5432 }
    $db = $u.AbsolutePath.TrimStart('/')
    if ([string]::IsNullOrWhiteSpace($db)) { $db = 'remoteassist' }
    return [pscustomobject]@{
        Host     = $u.Host
        Port     = $port
        User     = $user
        Password = $pass
        Database = $db
        Local    = ($u.Host -eq '127.0.0.1' -or $u.Host -eq 'localhost' -or $u.Host -eq '::1')
    }
}

function Test-TcpPort([string]$host_, [int]$port, [int]$timeoutMs = 1500) {
    $client = New-Object System.Net.Sockets.TcpClient
    try {
        $iar = $client.BeginConnect($host_, $port, $null, $null)
        if ($iar.AsyncWaitHandle.WaitOne($timeoutMs, $false)) {
            $client.EndConnect($iar)
            return $true
        }
        return $false
    } catch {
        return $false
    } finally {
        $client.Close()
    }
}

# 在本机找可用的 PG 客户端：PATH 里的 psql 优先，其次本地 PG 容器里的 psql
function Resolve-PsqlClient {
    if (Get-Command psql -ErrorAction SilentlyContinue) {
        $script:PsqlMode = 'psql'
        return $true
    }
    if (-not (Get-Command docker -ErrorAction SilentlyContinue)) { return $false }
    $names = @()
    try {
        $names = @(& docker ps --filter ("publish={0}" -f $script:Pg.Port) --format '{{.Names}}' 2>$null)
    } catch {
        return $false
    }
    if ($names.Count -eq 0) { return $false }
    # 本项目自带的容器名优先
    $pick = $names | Where-Object { $_ -eq 'ra-pg' } | Select-Object -First 1
    if (-not $pick) { $pick = $names[0] }
    $script:Container = $pick
    $script:PsqlMode = 'docker'
    return $true
}

# 执行一段 SQL（-Atc：无表头、元组分隔、执行后退出），返回 @{Ok;Out}
function Invoke-Psql([string]$sql, [string]$database = 'postgres') {
    $raw = @()
    $code = 1
    if ($script:PsqlMode -eq 'psql') {
        $old = $env:PGPASSWORD
        $env:PGPASSWORD = $script:Pg.Password
        try {
            $raw = @(& psql -h $script:Pg.Host -p $script:Pg.Port -U $script:Pg.User -d $database -Atc $sql 2>&1)
            $code = $LASTEXITCODE
        } finally {
            $env:PGPASSWORD = $old
        }
    } elseif ($script:PsqlMode -eq 'docker') {
        $raw = @(& docker exec $script:Container psql -U $script:Pg.User -d $database -Atc $sql 2>&1)
        $code = $LASTEXITCODE
    } else {
        return [pscustomobject]@{ Ok = $false; Out = 'no client' }
    }
    $text = ($raw | ForEach-Object { "$_" }) -join "`n"
    return [pscustomobject]@{ Ok = ($code -eq 0); Out = $text.Trim() }
}

# --------------------------------------------------------------------------
Write-Banner

# 1. Go 工具链
Write-Step 1 'Go 工具链'
$goCmd = Get-Command go -ErrorAction SilentlyContinue
if ($goCmd) {
    $goVer = (& go version 2>&1) -join ' '
    Write-Ok $goVer
} else {
    Write-Warn '未找到 go 命令，无法从源码编译；只运行已编译好的 bin\helper.exe 时不需要 Go'
}

# 2. 连接串解析
Write-Step 2 '数据库连接串（RA_PG_DSN）'
if ([string]::IsNullOrWhiteSpace($Dsn)) { $Dsn = $script:DefaultDsn }
$script:Pg = Parse-PgDsn $Dsn
if ($null -eq $script:Pg) {
    Write-Fail ("无法解析连接串：{0}" -f $Dsn)
    Write-Note '正确格式：postgres://用户:口令@主机:端口/库名?sslmode=disable'
} else {
    Write-Ok ("{0}:{1}/{2}  用户 {3}" -f $script:Pg.Host, $script:Pg.Port, $script:Pg.Database, $script:Pg.User)
    if ($script:Pg.Database -notmatch '^[A-Za-z0-9_]+$') {
        Write-Warn '库名含非常规字符，自动建库会被跳过'
    }
}

# 3. PostgreSQL 端口
Write-Step 3 'PostgreSQL 端口连通性'
if ($null -eq $script:Pg) {
    Write-Warn '连接串无效，跳过'
} elseif (Test-TcpPort $script:Pg.Host $script:Pg.Port) {
    Write-Ok ("{0}:{1} 可连接" -f $script:Pg.Host, $script:Pg.Port)
} else {
    Write-Fail ("连不上 {0}:{1}" -f $script:Pg.Host, $script:Pg.Port)
    if ($script:Pg.Local) {
        Write-Note '本机 PG 没起来时，用项目自带容器启动：'
        Write-Note '    docker start ra-pg        （首次没有容器时见 README「数据库」一节）'
    } else {
        Write-Note '确认远端 PostgreSQL 已启动、防火墙放行该端口。'
    }
}

# 4. 数据库是否存在（能连通时自动创建）
Write-Step 4 '目标数据库是否存在'
$dbReady = $false
if ($null -eq $script:Pg -or -not (Test-TcpPort $script:Pg.Host $script:Pg.Port -timeoutMs 800)) {
    Write-Warn 'PG 未连通，跳过建库检查（库由 PostgreSQL 自身创建，helper 不会自动建库）'
} elseif (-not (Resolve-PsqlClient)) {
    Write-Warn '找不到可用的 psql（PATH 与本地 PG 容器都没有），只做了端口检查'
    Write-Note '手工建库命令（在能连到该实例的机器上执行）：'
    Write-Note ("    psql -h {0} -p {1} -U {2} -d postgres -c ""CREATE DATABASE {3};""" -f $script:Pg.Host, $script:Pg.Port, $script:Pg.User, $script:Pg.Database)
} else {
    if ($script:PsqlMode -eq 'docker') {
        Write-Note ("SQL 经由容器 {0} 执行" -f $script:Container)
    }
    $probe = Invoke-Psql ("SELECT 1 FROM pg_database WHERE datname = '{0}'" -f $script:Pg.Database)
    if (-not $probe.Ok) {
        Write-Warn ("无法查询数据库列表：{0}" -f ($probe.Out -split "`n")[0])
        Write-Note '库大概率需要手工确认（口令错误 / 用户无权限 / 实例不允许远程连接）。'
    } elseif ($probe.Out -eq '1') {
        Write-Ok ("数据库 {0} 已存在" -f $script:Pg.Database)
        $dbReady = $true
    } else {
        Write-Warn ("数据库 {0} 不存在，尝试创建" -f $script:Pg.Database)
        $create = Invoke-Psql ("CREATE DATABASE {0}" -f $script:Pg.Database)
        if ($create.Ok) {
            Write-Ok '创建成功（表结构会在 helper 首次启动时自动建立）'
            $dbReady = $true
        } else {
            Write-Fail ("自动建库失败：{0}" -f ($create.Out -split "`n")[0])
            Write-Note '用有建库权限的账号手工执行：'
            Write-Note ("    psql -h {0} -p {1} -U <管理员> -d postgres -c ""CREATE DATABASE {2};""" -f $script:Pg.Host, $script:Pg.Port, $script:Pg.Database)
        }
    }
}

# 5. 数据库结构版本
Write-Step 5 '数据库结构版本（schema_version）'
if (-not $dbReady) {
    Write-Warn '数据库尚未就绪，跳过（首次启动会自动建表并写入版本号）'
} else {
    $ver = Invoke-Psql 'SELECT value FROM meta WHERE key = ''schema_version''' $script:Pg.Database
    if ($ver.Ok -and $ver.Out) {
        Write-Ok ("已初始化，当前版本 {0}" -f $ver.Out)
        # 代码里的期望版本（helper/internal/store/store.go 的 schemaVersion）
        $storeGo = Join-Path $script:Root 'helper\internal\store\store.go'
        if (Test-Path $storeGo) {
            $m = Select-String -Path $storeGo -Pattern 'const schemaVersion\s*=\s*(\d+)' | Select-Object -First 1
            if ($m) {
                $expect = [int]$m.Matches[0].Groups[1].Value
                if ([int]$ver.Out -lt $expect) {
                    Write-Note ("代码版本为 {0}，下次启动 helper 会自动补齐新增表结构" -f $expect)
                } elseif ([int]$ver.Out -gt $expect) {
                    Write-Warn ("库里版本 {0} 高于当前代码的 {1}，可能是用旧代码连了新库" -f $ver.Out, $expect)
                }
            }
        }
    } elseif ($ver.Ok) {
        Write-Ok '库是空的，尚未建表（helper 首次启动时会自动执行 schema.sql）'
    } else {
        # 表不存在时 psql 会报 relation "meta" does not exist
        if ($ver.Out -match 'does not exist|不存在') {
            Write-Ok '库是空的，尚未建表（helper 首次启动时会自动执行 schema.sql）'
        } else {
            Write-Warn ("读取版本号失败：{0}" -f ($ver.Out -split "`n")[0])
        }
    }
}

# 6. 监听端口
Write-Step 6 '监听端口（RA_LISTEN / 默认 :8080）'
$listen = $script:DefaultListen
if ($env:RA_LISTEN) { $listen = $env:RA_LISTEN }
$portText = ($listen -split ':')[-1]
$portNum = 0
if (-not [int]::TryParse($portText, [ref]$portNum)) {
    Write-Warn ("RA_LISTEN 格式看不懂：{0}（应形如 :8080 或 0.0.0.0:8080）" -f $listen)
} elseif (Test-TcpPort '127.0.0.1' $portNum -timeoutMs 800) {
    $owner = ''
    try {
        $conn = Get-NetTCPConnection -LocalPort $portNum -State Listen -ErrorAction Stop | Select-Object -First 1
        if ($conn) {
            $proc = Get-Process -Id $conn.OwningProcess -ErrorAction SilentlyContinue
            if ($proc) { $owner = ("（被 {0} 占用，PID {1}）" -f $proc.ProcessName, $proc.Id) }
        }
    } catch { }
    Write-Warn ("端口 {0} 已被占用{1}" -f $portNum, $owner)
    Write-Note '多半是本机已有一个 helper 在跑：先结束它，或换端口启动'
    Write-Note ("    `$env:RA_LISTEN=':18080'; .\bin\helper.exe")
    Write-Note '同时记得把被控端 config.json 的 server_addr 改成对应端口'
} else {
    Write-Ok ("端口 {0} 空闲" -f $portNum)
}

# 7. 运行数据目录
Write-Step 7 '运行数据目录（RA_HOME / 默认 exe 所在目录）'
if ($env:RA_HOME) {
    $dataDir = $env:RA_HOME
} else {
    $dataDir = Join-Path $script:Root 'bin'
}
if (-not (Test-Path $dataDir)) {
    try {
        New-Item -ItemType Directory -Path $dataDir -Force | Out-Null
        Write-Ok ("已创建 {0}" -f $dataDir)
    } catch {
        Write-Fail ("目录不存在且无法创建：{0}" -f $dataDir)
    }
}
if (Test-Path $dataDir) {
    $probeFile = Join-Path $dataDir ('.init-probe-{0}.tmp' -f $PID)
    try {
        Set-Content -Path $probeFile -Value 'ok' -Encoding ASCII -ErrorAction Stop
        Remove-Item $probeFile -Force
        Write-Ok ("{0} 可写（logs/ 与 files/ 会建在这里）" -f $dataDir)
    } catch {
        Write-Fail ("{0} 不可写：{1}" -f $dataDir, $_.Exception.Message)
    }
}

# 8. helper.exe 与编译
Write-Step 8 'helper.exe 是否已编译'
$helperExe = Join-Path $script:Root 'bin\helper.exe'
if (Test-Path $helperExe) {
    $sizeMb = [math]::Round((Get-Item $helperExe).Length / 1MB, 1)
    Write-Ok ("bin\helper.exe 已存在（{0} MB，{1}）" -f $sizeMb, (Get-Item $helperExe).LastWriteTime.ToString('yyyy-MM-dd HH:mm'))
} else {
    if ($Build) {
        if (-not $goCmd) {
            Write-Fail '需要编译但找不到 go 命令'
        } else {
            Write-Note '开始编译 bin\helper.exe ……'
            Push-Location (Join-Path $script:Root 'helper')
            try {
                & go build -o (Join-Path $script:Root 'bin\helper.exe') ./cmd/helper
                if ($LASTEXITCODE -eq 0) {
                    Write-Ok '编译完成'
                } else {
                    Write-Fail ("go build 失败，退出码 {0}" -f $LASTEXITCODE)
                }
            } finally {
                Pop-Location
            }
        }
    } elseif ($goCmd) {
        Write-Warn 'bin\helper.exe 不存在'
        Write-Note '编译：scripts\build-helper-windows.bat，或重新执行本脚本并加 -Build'
    } else {
        Write-Fail 'bin\helper.exe 不存在，且本机没有 go 工具链，无法编译'
    }
}

# --------------------------------------------------------------------------
# 汇总
# --------------------------------------------------------------------------
Write-Host '------------------------------------------------------------' -ForegroundColor DarkGray
if ($script:Fatal.Count -gt 0) {
    Write-Host ("存在 {0} 个阻塞问题，helper 目前无法正常启动：" -f $script:Fatal.Count) -ForegroundColor Red
    foreach ($item in $script:Fatal) { Write-Host ("  - {0}" -f $item) -ForegroundColor Red }
} else {
    Write-Host '没有阻塞问题，可以启动 helper。' -ForegroundColor Green
}
if ($script:Warnings.Count -gt 0) {
    Write-Host ("另有 {0} 条提醒：" -f $script:Warnings.Count) -ForegroundColor Yellow
    foreach ($item in $script:Warnings) { Write-Host ("  - {0}" -f $item) -ForegroundColor Yellow }
}

Write-Host ''
Write-Host '下一步：' -ForegroundColor Cyan
Write-Host '  1) 启动协助者端：  .\bin\helper.exe' -ForegroundColor White
Write-Host '  2) 浏览器打开：    http://127.0.0.1:8080/   （首次登录 admin / admin123，登录后必须改口令）' -ForegroundColor White
Write-Host '  3) 被控端接入：    .\bin\user.exe   （在 user 目录配置好 server_addr 后运行）' -ForegroundColor White
Write-Host '------------------------------------------------------------' -ForegroundColor DarkGray

if ($script:Fatal.Count -gt 0) { exit 1 }
exit 0
