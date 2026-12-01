@echo off
setlocal EnableExtensions
title RemoteAssist Init ^| helper environment

rem 双击运行：调用同目录的 init-helper.ps1 做环境自检
rem 支持透传参数，例如  init-helper.bat -Build

powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0init-helper.ps1" %*
set "RC=%errorlevel%"

echo.
if "%RC%"=="0" (
    echo 自检结束：没有阻塞问题。
) else (
    echo 自检结束：存在阻塞问题，请按上面的提示处理后重试。
)
pause
exit /b %RC%
