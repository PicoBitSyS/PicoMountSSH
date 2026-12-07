//go:build windows

package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// --- tray: "PicoMountSSH.exe tray" -------------------------------------------
//
// A notification-area icon started at logon (scheduled task, highest
// privileges, so it can start/stop the service without a UAC prompt).

const (
	trayArg       = "tray"
	trayTaskName  = "PicoMountSSH Tray"
	trayMutex     = `Local\Pico.PicoMountSSH.Tray`
	trayClassName = "PicoMountSSHTray"
	trayNotifyArg = "notify" // show a "still running in the tray" balloon on start

	wmTrayIcon  = wmApp + 10
	wmTrayQueue = wmApp + 11
	wmNull      = 0x0000

	nimAdd        = 0
	nimModify     = 1
	nimDelete     = 2
	nifMessage    = 0x01
	nifIcon       = 0x02
	nifTip        = 0x04
	nifInfo       = 0x10
	niifInfo      = 0x01
	niifNoSound   = 0x10
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205
	mfString      = 0x0000
	mfGrayed      = 0x0001
	mfSeparator   = 0x0800
	mfDefault     = 0x1000 // via SetMenuDefaultItem
	tpmRightBtn   = 0x0002
	tpmReturnCmd  = 0x0100
	tpmBottomAlgn = 0x0020

	cmdOpen = 1 + iota
	cmdMount
	cmdUnmount
	cmdSettings
	cmdLog
	cmdExit
	cmdUnmountExit
)

var (
	pShellNotifyIcon     = sh32.NewProc("Shell_NotifyIconW")
	pCreatePopupMenu     = u32.NewProc("CreatePopupMenu")
	pAppendMenu          = u32.NewProc("AppendMenuW")
	pTrackPopupMenu      = u32.NewProc("TrackPopupMenu")
	pDestroyMenu         = u32.NewProc("DestroyMenu")
	pSetMenuDefaultItem  = u32.NewProc("SetMenuDefaultItem")
	pGetCursorPos        = u32.NewProc("GetCursorPos")
	pSetForegroundWindow = u32.NewProc("SetForegroundWindow")
	pRegisterWindowMsg   = u32.NewProc("RegisterWindowMessageW")
	trayWndProcCB        = syscall.NewCallback(trayWndProc)
	trayQ                = make(chan func(), 32)
	tray                 *trayState
)

type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	TimeoutVersion  uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUID            windows.GUID
	BalloonIcon     uintptr
}

type trayState struct {
	hwnd           uintptr
	icon           uintptr
	taskbarCreated uint32
	cfg            Config
	svc            serviceState
	mounted        bool
	busy           bool
	known          bool // first status read done (no balloon for the initial state)
}

func copyUTF16(dst []uint16, s string) {
	u := utf16.Encode([]rune(s))
	if len(u) > len(dst)-1 {
		u = u[:len(dst)-1]
	}
	copy(dst, u)
	dst[len(u)] = 0
}

func (t *trayState) nid() notifyIconData {
	var n notifyIconData
	n.Size = uint32(unsafe.Sizeof(n))
	n.Wnd = t.hwnd
	n.ID = 1
	return n
}

func (t *trayState) add() {
	n := t.nid()
	n.Flags = nifMessage | nifIcon | nifTip
	n.CallbackMessage = wmTrayIcon
	n.Icon = t.icon
	copyUTF16(n.Tip[:], t.tooltip())
	pShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&n)))
}

func (t *trayState) remove() {
	n := t.nid()
	pShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&n)))
}

func (t *trayState) balloon(title, text string) {
	n := t.nid()
	n.Flags = nifInfo
	n.InfoFlags = niifInfo | niifNoSound
	copyUTF16(n.InfoTitle[:], title)
	copyUTF16(n.Info[:], text)
	pShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&n)))
}

func (t *trayState) drive() string {
	if t.cfg.DriveLetter == "" {
		return "drive"
	}
	return t.cfg.DriveLetter + ":"
}

func (t *trayState) statusText() string {
	switch {
	case !t.svc.Installed:
		return "Not set up - open Settings"
	case t.busy:
		return "Working ..."
	case t.mounted:
		return t.drive() + " mounted (" + t.cfg.Host + ")"
	case t.svc.State == svc.Running:
		return t.drive() + " connecting ..."
	default:
		return t.drive() + " stopped"
	}
}

func (t *trayState) tooltip() string { return windowTitle + "\n" + t.statusText() }

// refresh re-reads settings, service state and drive presence.
func (t *trayState) refresh() {
	if c, err := LoadConfig(); err == nil {
		t.cfg = c
	}
	t.svc = queryService()
	mounted := t.cfg.DriveLetter != "" && t.svc.Installed && t.svc.State == svc.Running && driveInUse(t.cfg.DriveLetter)
	if t.known && mounted != t.mounted && !t.busy {
		if mounted {
			t.balloon(windowTitle, t.drive()+" is mounted.")
		} else {
			t.balloon(windowTitle, t.drive()+" is no longer mounted.")
		}
	}
	t.mounted, t.known = mounted, true
	n := t.nid()
	n.Flags = nifTip
	copyUTF16(n.Tip[:], t.tooltip())
	pShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&n)))
}

func trayPost(fn func()) {
	trayQ <- fn
	pPostMessage.Call(tray.hwnd, wmTrayQueue, 0, 0)
}

func (t *trayState) async(fn func() error, ok string) {
	t.busy = true
	t.refresh()
	go func() {
		err := fn()
		trayPost(func() {
			t.busy = false
			if err != nil {
				log.Printf("[ERR] tray: %v", err)
				t.balloon(windowTitle, "Error: "+err.Error())
			} else if ok != "" {
				log.Printf("[OK] tray: %s", ok)
			}
			t.refresh()
		})
	}()
}

func (t *trayState) showMenu() {
	t.refresh()
	m, _, _ := pCreatePopupMenu.Call()
	add := func(id int, text string, enabled bool) {
		f := uintptr(mfString)
		if !enabled {
			f |= mfGrayed
		}
		pAppendMenu.Call(m, f, uintptr(id), uintptr(unsafe.Pointer(u16(text))))
	}
	sep := func() { pAppendMenu.Call(m, mfSeparator, 0, 0) }
	add(0, t.statusText(), false)
	sep()
	add(cmdOpen, "Open "+t.drive(), t.mounted)
	add(cmdMount, "Mount (start)", !t.busy && t.svc.Installed && t.svc.State == svc.Stopped)
	add(cmdUnmount, "Unmount (stop)", !t.busy && t.svc.Installed && t.svc.State != svc.Stopped)
	sep()
	add(cmdSettings, "Settings ...", true)
	add(cmdLog, "Open log", true)
	sep()
	add(cmdExit, "Exit (keep "+t.drive()+" mounted)", true)
	add(cmdUnmountExit, "Unmount and exit", t.svc.Installed && t.svc.State != svc.Stopped)
	if t.mounted {
		pSetMenuDefaultItem.Call(m, cmdOpen, 0)
	}
	var pt struct{ X, Y int32 }
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWindow.Call(t.hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(m, tpmRightBtn|tpmReturnCmd|tpmBottomAlgn, uintptr(pt.X), uintptr(pt.Y), 0, t.hwnd, 0)
	pPostMessage.Call(t.hwnd, wmNull, 0, 0)
	pDestroyMenu.Call(m)
	t.command(int(cmd))
}

func (t *trayState) command(cmd int) {
	switch cmd {
	case cmdOpen:
		if t.mounted {
			pShellExecute.Call(t.hwnd, uintptr(unsafe.Pointer(u16("open"))), uintptr(unsafe.Pointer(u16(t.drive()+`\`))), 0, 0, swShow)
		}
	case cmdMount:
		t.async(startService, "service started")
	case cmdUnmount:
		t.async(stopService, "service stopped")
	case cmdSettings:
		if exe, err := os.Executable(); err == nil {
			_ = exec.Command(exe).Start()
		}
	case cmdLog:
		pShellExecute.Call(t.hwnd, uintptr(unsafe.Pointer(u16("open"))), uintptr(unsafe.Pointer(u16("notepad.exe"))),
			uintptr(unsafe.Pointer(u16(`"`+logPath()+`"`))), 0, swShow)
	case cmdExit:
		pDestroyWindow.Call(t.hwnd)
	case cmdUnmountExit:
		t.busy = true
		t.refresh()
		go func() {
			if err := stopService(); err != nil {
				log.Printf("[ERR] tray: stop: %v", err)
			}
			trayPost(func() { pDestroyWindow.Call(t.hwnd) })
		}()
	}
}

func trayWndProc(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	t := tray
	if t == nil || t.hwnd == 0 {
		r, _, _ := pDefWindowProc.Call(hwnd, uintptr(msg), wp, lp)
		return r
	}
	switch {
	case msg == wmTrayIcon:
		switch uint32(lp & 0xFFFF) {
		case wmRButtonUp:
			t.showMenu()
		case wmLButtonDbl:
			if t.refresh(); t.mounted {
				t.command(cmdOpen)
			} else {
				t.showMenu()
			}
		}
		return 0
	case msg == wmTrayQueue:
		for {
			select {
			case fn := <-trayQ:
				fn()
			default:
				return 0
			}
		}
	case msg == wmTimer:
		if !t.busy {
			t.refresh()
		}
		return 0
	case t.taskbarCreated != 0 && msg == t.taskbarCreated:
		t.add() // Explorer restarted
		return 0
	case msg == wmDestroy:
		t.remove()
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProc.Call(hwnd, uintptr(msg), wp, lp)
	return r
}

func runTray() error {
	name, _ := windows.UTF16PtrFromString(trayMutex)
	h, err := windows.CreateMutex(nil, false, name)
	if err == windows.ERROR_ALREADY_EXISTS {
		return nil // already running
	}
	if h != 0 {
		defer windows.CloseHandle(h)
	}

	inst, _, _ := pGetModuleHandle.Call(0)
	className := u16(trayClassName)
	wc := wndClassEx{WndProc: trayWndProcCB, Instance: inst, ClassName: className}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if r, _, err := pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return fmt.Errorf("RegisterClassEx: %v", err)
	}
	t := &trayState{}
	tray = t
	hwnd, _, err := pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(u16(windowTitle))),
		0, 0, 0, 0, 0, 0, 0, inst, 0)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowEx: %v", err)
	}
	t.hwnd = hwnd
	t.icon, _, _ = loadImageW.Call(inst, windowIconID, imageIcon, 16, 16, lrShared)
	tc, _, _ := pRegisterWindowMsg.Call(uintptr(unsafe.Pointer(u16("TaskbarCreated"))))
	t.taskbarCreated = uint32(tc)
	t.refresh()
	t.add()
	if len(os.Args) > 2 && os.Args[2] == trayNotifyArg {
		t.balloon(windowTitle, "Still running in the notification area. Right-click the icon for options.")
	}
	pSetTimer.Call(hwnd, 1, 3000, 0)
	log.Printf("[OK] tray started")

	var m msgT
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	log.Printf("[OK] tray exited")
	return nil
}

// --- service start -------------------------------------------------------------

func startService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("service is not installed - open Settings and Save & Apply")
	}
	defer s.Close()
	if q, err := s.Query(); err == nil && q.State == svc.Running {
		return nil
	}
	if err := s.Start(); err != nil {
		return err
	}
	return waitState(s, svc.Running, 30*time.Second)
}

// --- logon task ------------------------------------------------------------------

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

func trayTaskXML(username, exe string) string {
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Pico Mount SSH notification-area icon</Description></RegistrationInfo>
  <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>` + xmlEscape(username) + `</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>` + xmlEscape(username) + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>HighestAvailable</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author"><Exec><Command>` + xmlEscape(exe) + `</Command><Arguments>` + trayArg + `</Arguments></Exec></Actions>
</Task>`
}

// installTrayTask registers the tray to start at logon of the current user
// with highest privileges (no UAC prompt), and starts it now. An existing,
// enabled task for the same user and exe is left untouched.
func installTrayTask() error {
	u, err := user.Current()
	if err != nil {
		return err
	}
	exe := installedExePath()
	return withTaskFolder(func(folder unsafe.Pointer) error {
		task, err := getTask(folder, trayTaskName)
		if err != nil {
			return fmt.Errorf("read logon task: %w", err)
		}
		if task != nil {
			x := strings.ToLower(taskXML(task))
			if !taskEnabled(task) || !strings.Contains(x, strings.ToLower(xmlEscape(exe))) ||
				!strings.Contains(x, strings.ToLower(xmlEscape(u.Username))) {
				releaseCOM(task)
				task = nil
			}
		}
		if task == nil {
			if task, err = registerTask(folder, trayTaskName, trayTaskXML(u.Username, exe)); err != nil {
				return fmt.Errorf("create logon task: %w", err)
			}
		}
		defer releaseCOM(task)
		if !trayRunning() {
			_ = runTask(task)
		}
		return nil
	})
}

func removeTrayTask() {
	_ = withTaskFolder(func(folder unsafe.Pointer) error { return deleteTask(folder, trayTaskName) })
}

var pFindWindow = u32.NewProc("FindWindowW")

func trayWindow() uintptr {
	h, _, _ := pFindWindow.Call(uintptr(unsafe.Pointer(u16(trayClassName))), 0)
	return h
}

func trayRunning() bool { return trayWindow() != 0 }

// startTray launches the tray icon if it is not already running.
func startTray() error {
	if trayRunning() {
		return nil
	}
	exe := installedExePath()
	if _, err := os.Stat(exe); err != nil {
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	return exec.Command(exe, trayArg, trayNotifyArg).Start()
}

// closeTray asks a running tray icon to exit; the drive stays mounted.
func closeTray() {
	if h := trayWindow(); h != 0 {
		pPostMessage.Call(h, wmClose, 0, 0)
	}
}
