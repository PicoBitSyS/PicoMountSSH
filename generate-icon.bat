@echo off
setlocal EnableExtensions
cd /d "%~dp0"

where go >nul 2>&1
if errorlevel 1 (
  echo [ERROR] Go is not installed or not in PATH.
  exit /b 1
)

if not exist icon.ico (
  echo Drawing icon.ico...
  go run ./tools/mkicon
  if errorlevel 1 exit /b 1
)

where go-winres >nul 2>&1
if errorlevel 1 (
  echo Installing go-winres...
  go install github.com/tc-hib/go-winres@v0.3.3
  if errorlevel 1 exit /b 1
)

go-winres simply --arch amd64 --no-suffix --out rsrc --manifest gui --icon icon.ico --product-name "Pico Mount SSH" --file-description "Mount an SFTP folder as a Windows drive at boot" --original-filename "PicoMountSSH.exe"
if errorlevel 1 exit /b 1
if exist rsrc move /Y rsrc rsrc.syso >nul
rem simply writes asInvoker; winres.json sets highestAvailable
go-winres make --in winres.json --arch amd64 --no-suffix --out rsrc.syso
if errorlevel 1 exit /b 1
echo [OK] icon.ico and rsrc.syso ready
endlocal
