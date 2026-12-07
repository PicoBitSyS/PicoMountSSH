//go:build windows

package main

import (
	"log"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const (
	appName        = "PicoMountSSH"
	exeName        = "PicoMountSSH.exe"
	windowTitle    = "Pico Mount SSH"
	appUserModelID = "Pico.PicoMountSSH"
)

func main() {
	// Mount child process started by the service.
	if len(os.Args) > 1 && os.Args[1] == mountChildArg {
		runMountChild()
		return
	}
	// Notification-area icon, started at logon by a scheduled task.
	if len(os.Args) > 1 && os.Args[1] == trayArg {
		runtime.LockOSThread()
		setupLogging("[tray]")
		if err := runTray(); err != nil {
			log.Printf("[ERR] tray: %v", err)
			os.Exit(1)
		}
		return
	}
	// Started by the Service Control Manager: run headless.
	if isSvc, err := svc.IsWindowsService(); err == nil && isSvc {
		runService()
		return
	}

	runtime.LockOSThread()
	setupLogging("[gui]")
	if !windows.GetCurrentProcessToken().IsElevated() {
		nativeMessageBox(windowTitle, "Pico Mount SSH must run as Administrator.\r\n\r\nIt installs a Windows service and stores settings under ProgramData.")
		os.Exit(1)
	}
	if err := initIdentity(true); err != nil {
		log.Printf("[WARN] identity: %v", err)
	}
	if err := runWindow(); err != nil {
		nativeMessageBox(windowTitle, err.Error())
		os.Exit(1)
	}
}

var procMessageBox = windows.NewLazySystemDLL("user32.dll").NewProc("MessageBoxW")

func nativeMessageBox(title, body string) {
	messageBox(0, title, body, windows.MB_OK|windows.MB_ICONERROR)
}

func messageBox(owner uintptr, title, body string, flags uint32) int {
	t, _ := windows.UTF16PtrFromString(title)
	b, _ := windows.UTF16PtrFromString(body)
	r, _, _ := procMessageBox.Call(owner, uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(t)), uintptr(flags))
	return int(r)
}
