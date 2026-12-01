# 构建 Android 被控端 APK —— 不依赖 Gradle / Android Studio。
#
# 依赖只有两样：
#   1. Android SDK 的 build-tools（aapt2 / d8 / zipalign / apksigner）与 platforms/*/android.jar
#   2. JDK 的 javac / keytool
#
# 用法（在仓库根目录或任意目录均可）：
#   powershell -ExecutionPolicy Bypass -File scripts\build-android-apk.ps1
# 或双击 scripts\build-android-apk.bat。
# 可用环境变量 ANDROID_SDK_ROOT 指定 SDK 位置，默认 E:\android-sdk；产物在 android\build\。

param(
    [string]$SdkRoot = $(if ($env:ANDROID_SDK_ROOT) { $env:ANDROID_SDK_ROOT } else { 'E:\android-sdk' }),
    [string]$Platform = 'android-35'
)

$ErrorActionPreference = 'Stop'

# 脚本在 scripts\ 下，Android 工程在仓库根的 android\：两者都用绝对路径解析，
# 从任意工作目录调用都不会找错目录。
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$android = Join-Path (Split-Path -Parent $here) 'android'
if (-not (Test-Path (Join-Path $android 'app'))) {
    throw "找不到 Android 工程：$android（本脚本应放在仓库的 scripts\ 目录下）"
}
$main = Join-Path $android 'app\src\main'
$out = Join-Path $android 'build'

$androidJar = Join-Path $SdkRoot "platforms\$Platform\android.jar"
if (-not (Test-Path $androidJar)) {
    throw "找不到 android.jar：$androidJar（请先下载 platform-$Platform）"
}

# build-tools 目录名随版本变化（r35 解压出来叫 android-15），这里不写死
$btRoot = Join-Path $SdkRoot 'bt'
if (-not (Test-Path $btRoot)) { $btRoot = Join-Path $SdkRoot 'build-tools' }
$btDir = Get-ChildItem $btRoot -Directory | Select-Object -First 1
if (-not $btDir) { throw "找不到 build-tools 目录：$btRoot" }

$aapt2 = Join-Path $btDir.FullName 'aapt2.exe'
$d8 = Join-Path $btDir.FullName 'd8.bat'
$zipalign = Join-Path $btDir.FullName 'zipalign.exe'
$apksigner = Join-Path $btDir.FullName 'apksigner.bat'
foreach ($p in @($aapt2, $d8, $zipalign, $apksigner)) {
    if (-not (Test-Path $p)) { throw "缺少工具：$p" }
}

Remove-Item $out -Recurse -Force -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path $out | Out-Null
$classes = Join-Path $out 'classes'
$dex = Join-Path $out 'dex'
New-Item -ItemType Directory -Force -Path $classes, $dex | Out-Null

Write-Host '[1/6] 编译资源'
& $aapt2 compile --dir (Join-Path $main 'res') -o (Join-Path $out 'res.zip')
if ($LASTEXITCODE -ne 0) { throw 'aapt2 compile 失败' }

Write-Host '[2/6] 链接资源与清单'
$baseApk = Join-Path $out 'base.apk'
& $aapt2 link -o $baseApk `
    -I $androidJar `
    --manifest (Join-Path $main 'AndroidManifest.xml') `
    -R (Join-Path $out 'res.zip') `
    --min-sdk-version 26 --target-sdk-version 35 `
    --version-code 1 --version-name '0.1.0' `
    --auto-add-overlay
if ($LASTEXITCODE -ne 0) { throw 'aapt2 link 失败' }

Write-Host '[3/6] 编译 Java'
$srcs = Get-ChildItem (Join-Path $main 'java') -Recurse -Filter *.java | ForEach-Object { $_.FullName }
& javac -encoding UTF-8 --release 17 -Xlint:-options `
    -cp $androidJar -d $classes @srcs
if ($LASTEXITCODE -ne 0) { throw 'javac 失败' }

Write-Host '[4/6] 生成 dex'
$classesZip = Join-Path $out 'classes.zip'
Compress-Archive -Path (Join-Path $classes '*') -DestinationPath $classesZip -Force
& $d8 --release --min-api 26 --lib $androidJar --output $dex $classesZip
if ($LASTEXITCODE -ne 0) { throw 'd8 失败' }

Write-Host '[5/6] 打包与对齐'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$unsigned = Join-Path $out 'unsigned.apk'
Copy-Item $baseApk $unsigned -Force
$zip = [System.IO.Compression.ZipFile]::Open($unsigned, 'Update')
[System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile(
    $zip, (Join-Path $dex 'classes.dex'), 'classes.dex') | Out-Null
$zip.Dispose()

$aligned = Join-Path $out 'aligned.apk'
& $zipalign -f 4 $unsigned $aligned
if ($LASTEXITCODE -ne 0) { throw 'zipalign 失败' }

Write-Host '[6/6] 签名'
$ks = Join-Path $android 'debug.keystore'
if (-not (Test-Path $ks)) {
    & keytool -genkeypair -keystore $ks -alias ra -storepass android -keypass android `
        -keyalg RSA -keysize 2048 -validity 10000 -dname 'CN=RemoteAssist Bot' | Out-Null
    if ($LASTEXITCODE -ne 0) { throw 'keytool 失败' }
}
$final = Join-Path $out 'remoteassist-bot.apk'
& $apksigner sign --ks $ks --ks-pass pass:android --key-pass pass:android --out $final $aligned
if ($LASTEXITCODE -ne 0) { throw 'apksigner 失败' }
& $apksigner verify $final | Out-Null
if ($LASTEXITCODE -ne 0) { throw 'APK 签名校验失败' }

$size = [math]::Round((Get-Item $final).Length / 1KB, 1)
Write-Host "完成：$final（$size KB）"
