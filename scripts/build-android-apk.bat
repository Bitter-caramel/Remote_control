@echo off
setlocal EnableExtensions
for /F %%a in ('echo prompt $E ^| cmd') do set "ESC=%%a"
title RemoteAssist Build ^| android bot ^| apk

cd /d "%~dp0" || goto :path_fail

echo.
echo %ESC%[96m============================================================%ESC%[0m
echo %ESC%[96m   RemoteAssist :: Build%ESC%[0m
echo %ESC%[96m============================================================%ESC%[0m
echo    Component : %ESC%[93mandroid bot (client, screen capture)%ESC%[0m
echo    Output    : android\build\remoteassist-bot.apk
echo    SDK       : %ANDROID_SDK_ROOT%
echo    Time      : %DATE% %TIME%
echo ------------------------------------------------------------

powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0build-android-apk.ps1" %*
set "RC=%errorlevel%"

echo ------------------------------------------------------------
if not "%RC%"=="0" (
    echo    %ESC%[91m[ERROR] build failed, exit code %RC%%ESC%[0m
    echo    %ESC%[90mneed Android SDK ^(aapt2/d8/zipalign/apksigner) + JDK 17+, set ANDROID_SDK_ROOT%ESC%[0m
    echo.
    pause
    exit /b %RC%
)

for %%F in ("%~dp0..\android\build\remoteassist-bot.apk") do echo    %ESC%[90martifact  : remoteassist-bot.apk ^| %%~zF bytes%ESC%[0m
echo    %ESC%[90minstall   : adb install -r android\build\remoteassist-bot.apk%ESC%[0m
echo.
pause
exit /b 0

:path_fail
echo %ESC%[91m[ERROR] cannot cd to %~dp0%ESC%[0m
pause
exit /b 1
