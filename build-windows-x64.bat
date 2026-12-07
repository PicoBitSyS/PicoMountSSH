@echo off
setlocal EnableExtensions

set "APP_TITLE=Pico Mount SSH"
set "APP_NAME=PicoMountSSH"
set "EXE_FILE=%APP_NAME%.exe"

echo ===================================================
echo   %APP_TITLE% - Build Windows x64 (amd64)
echo ===================================================
echo.

cd /d "%~dp0"

where go >nul 2>&1
if errorlevel 1 (
    echo [ERROR] Go is not installed or not in PATH.
    exit /b 1
)

set GOOS=windows
set GOARCH=amd64
set CGO_ENABLED=0
set GOTOOLCHAIN=go1.26.3

if not exist rsrc.syso (
    echo Generating icon resources...
    call generate-icon.bat
    if errorlevel 1 (
        echo [ERROR] generate-icon.bat
        exit /b 1
    )
)

echo go mod tidy...
go mod tidy
if errorlevel 1 (
    echo [ERROR] go mod tidy
    exit /b 1
)

echo go vet...
go vet .
if errorlevel 1 (
    echo [ERROR] go vet
    exit /b 1
)

tasklist /fi "imagename eq %EXE_FILE%" 2>nul | find /i "%EXE_FILE%" >nul
if not errorlevel 1 (
    echo Closing running %EXE_FILE% ...
    taskkill /im "%EXE_FILE%" /f >nul 2>nul
    ping -n 2 127.0.0.1 >nul
)

echo Building %EXE_FILE%...
go build -trimpath -ldflags="-s -w -H windowsgui" -o "%EXE_FILE%" .
if errorlevel 1 (
    echo [ERROR] build %EXE_FILE%
    exit /b 1
)

powershell -NoProfile -Command "$b=[IO.File]::ReadAllBytes('%EXE_FILE%'); $o=[BitConverter]::ToInt32($b,0x3C); $p=$o+24; $m=[BitConverter]::ToUInt16($b,$o+4); $os=[BitConverter]::ToUInt16($b,$p+40); $ss=[BitConverter]::ToUInt16($b,$p+48); $sub=[BitConverter]::ToUInt16($b,$p+68); Write-Host ('PE machine=0x{0:X4} subsystem={1} os={2} subsysver={3}' -f $m,$sub,$os,$ss); if ($m -ne 0x8664 -or $sub -ne 2 -or $os -gt 6 -or $ss -gt 6) { Write-Error 'unexpected PE header'; exit 1 }; $t=[Text.Encoding]::ASCII.GetString($b); if ($t -notmatch 'highestAvailable') { Write-Error 'manifest is not highestAvailable'; exit 1 }; Write-Host 'manifest: highestAvailable'"
if errorlevel 1 exit /b 1

echo.
echo [SUCCESS] %EXE_FILE% (Windows x64, single native Win32 exe, no WebView2, no .NET)
echo Runtime dependency: WinFsp (https://winfsp.dev/rel/) for the drive mount.
echo.
endlocal
