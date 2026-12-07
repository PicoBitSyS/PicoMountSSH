//go:build windows

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// --- Win32 bindings ----------------------------------------------------------

var (
	u32  = windows.NewLazySystemDLL("user32.dll")
	g32  = windows.NewLazySystemDLL("gdi32.dll")
	cc32 = windows.NewLazySystemDLL("comctl32.dll")
	cd32 = windows.NewLazySystemDLL("comdlg32.dll")
	sh32 = windows.NewLazySystemDLL("shell32.dll")
	k32  = windows.NewLazySystemDLL("kernel32.dll")

	pRegisterClassEx    = u32.NewProc("RegisterClassExW")
	pCreateWindowEx     = u32.NewProc("CreateWindowExW")
	pDefWindowProc      = u32.NewProc("DefWindowProcW")
	pGetMessage         = u32.NewProc("GetMessageW")
	pTranslateMessage   = u32.NewProc("TranslateMessage")
	pDispatchMessage    = u32.NewProc("DispatchMessageW")
	pIsDialogMessage    = u32.NewProc("IsDialogMessageW")
	pPostMessage        = u32.NewProc("PostMessageW")
	pSendMessage        = u32.NewProc("SendMessageW")
	pPostQuitMessage    = u32.NewProc("PostQuitMessage")
	pShowWindow         = u32.NewProc("ShowWindow")
	pUpdateWindow       = u32.NewProc("UpdateWindow")
	pSetWindowText      = u32.NewProc("SetWindowTextW")
	pGetWindowText      = u32.NewProc("GetWindowTextW")
	pGetWindowTextLen   = u32.NewProc("GetWindowTextLengthW")
	pEnableWindow       = u32.NewProc("EnableWindow")
	pLoadCursor         = u32.NewProc("LoadCursorW")
	pGetDC              = u32.NewProc("GetDC")
	pReleaseDC          = u32.NewProc("ReleaseDC")
	pAdjustWindowRectEx = u32.NewProc("AdjustWindowRectEx")
	pSetWindowPos       = u32.NewProc("SetWindowPos")
	pMoveWindow         = u32.NewProc("MoveWindow")
	pSetTimer           = u32.NewProc("SetTimer")
	pDestroyWindow      = u32.NewProc("DestroyWindow")
	pGetDpiForWindow    = u32.NewProc("GetDpiForWindow") // Windows 10 1607+
	pSetFocus           = u32.NewProc("SetFocus")

	pCreateFont         = g32.NewProc("CreateFontW")
	pDeleteObject       = g32.NewProc("DeleteObject")
	pSelectObject       = g32.NewProc("SelectObject")
	pGetTextExtentPoint = g32.NewProc("GetTextExtentPoint32W")
	pGetDeviceCaps      = g32.NewProc("GetDeviceCaps")

	pInitCommonControlsEx = cc32.NewProc("InitCommonControlsEx")
	pGetOpenFileName      = cd32.NewProc("GetOpenFileNameW")
	pShellExecute         = sh32.NewProc("ShellExecuteW")
	pGetModuleHandle      = k32.NewProc("GetModuleHandleW")
)

const (
	wsOverlapped   = 0x00000000
	wsCaption      = 0x00C00000
	wsSysMenu      = 0x00080000
	wsMinimizeBox  = 0x00020000
	wsChild        = 0x40000000
	wsVisible      = 0x10000000
	wsTabStop      = 0x00010000
	wsGroup        = 0x00020000
	wsVScroll      = 0x00200000
	wsClipSiblings = 0x04000000
	wsExClientEdge = 0x00000200
	wsExControlPar = 0x00010000

	esAutoHScroll = 0x0080
	esPassword    = 0x0020
	esReadOnly    = 0x0800
	ssLeft        = 0x0000
	ssNoPrefix    = 0x0080
	ssCenterImage = 0x0200
	bsPushButton  = 0x0000
	bsAutoCheck   = 0x0003
	bsAutoRadio   = 0x0009
	cbsDropList   = 0x0003

	wmDestroy    = 0x0002
	wmClose      = 0x0010
	wmSetFont    = 0x0030
	wmCommand    = 0x0111
	wmTimer      = 0x0113
	wmDpiChanged = 0x02E0
	wmApp        = 0x8000
	wmUIQueue    = wmApp + 1

	bmGetCheck     = 0x00F0
	bmSetCheck     = 0x00F1
	cbAddString    = 0x0143
	cbGetCurSel    = 0x0147
	cbSetCurSel    = 0x014E
	cbGetLBText    = 0x0148
	cbSetDropWidth = 0x0160
	emSetCueBanner = 0x1501

	swShow      = 5
	swpNoSize   = 0x0001
	swpNoMove   = 0x0002
	swpNoZOrder = 0x0004
	hwndBottom  = 1

	idcArrow   = 32512
	colorBtnFc = 15
	logPixelsX = 88

	mbOK          = 0x00000000
	mbYesNo       = 0x00000004
	mbIconError   = 0x00000010
	mbIconWarning = 0x00000030
	mbIconInfo    = 0x00000040
	mbDefButton2  = 0x00000100
	idYes         = 6
	idCancel      = 2
)

const (
	idHost = 100 + iota
	idPort
	idUser
	idAuthPw
	idAuthKey
	idPassword
	idKeyFile
	idBrowse
	idPassphrase
	idRemote
	idDrive
	idLabel
	idHostKey
	idTest
	idApply
	idStop
	idRemove
	idLog
	idClose
	idStatus
	idStartup
	idTray
)

const (
	startupText = "Start with Windows (mount at boot)"
	trayText    = "Tray icon at logon"
)

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type msgT struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
	Private uint32
}

type rect struct{ Left, Top, Right, Bottom int32 }

type openFileName struct {
	StructSize    uint32
	Owner         uintptr
	Instance      uintptr
	Filter        *uint16
	CustomFilter  *uint16
	MaxCustFilter uint32
	FilterIndex   uint32
	File          *uint16
	MaxFile       uint32
	FileTitle     *uint16
	MaxFileTitle  uint32
	InitialDir    *uint16
	Title         *uint16
	Flags         uint32
	FileOffset    uint16
	FileExtension uint16
	DefExt        *uint16
	CustData      uintptr
	Hook          uintptr
	TemplateName  *uint16
	Reserved      uintptr
	Reserved2     uint32
	FlagsEx       uint32
}

func u16(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }

func sendMsg(h uintptr, m uint32, w, l uintptr) uintptr {
	r, _, _ := pSendMessage.Call(h, uintptr(m), w, l)
	return r
}

func setText(h uintptr, s string) { pSetWindowText.Call(h, uintptr(unsafe.Pointer(u16(s)))) }

func getText(h uintptr) string {
	n, _, _ := pGetWindowTextLen.Call(h)
	buf := make([]uint16, n+1)
	pGetWindowText.Call(h, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return windows.UTF16ToString(buf)
}

func enable(h uintptr, on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	pEnableWindow.Call(h, v)
}

// --- window state ------------------------------------------------------------

type mainWindow struct {
	hwnd    uintptr
	inst    uintptr
	font    uintptr
	dpi     int
	fitting bool
	ctl     map[int]uintptr
	labels  map[string]uintptr
	order   []string // label creation order, used by layout
	cfg     Config   // last loaded/saved settings, with secrets
	message string
	busy    bool
}

var (
	win       *mainWindow
	wndProcCB = syscall.NewCallback(wndProc) // kept global so the GC never frees it
	uiq       = make(chan func(), 64)
)

// post runs fn on the UI thread (safe to call from worker goroutines).
func post(fn func()) {
	uiq <- fn
	pPostMessage.Call(win.hwnd, wmUIQueue, 0, 0)
}

func (w *mainWindow) px(v int) int32 { return int32(v * w.dpi / 96) }

func runWindow() error {
	type iccex struct{ Size, ICC uint32 }
	icc := iccex{Size: 8, ICC: 0x000000FF}
	pInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))

	inst, _, _ := pGetModuleHandle.Call(0)
	cursor, _, _ := pLoadCursor.Call(0, idcArrow)
	className := u16("PicoMountSSHWindow")
	wc := wndClassEx{
		WndProc:    wndProcCB,
		Instance:   inst,
		Cursor:     cursor,
		Background: colorBtnFc + 1,
		ClassName:  className,
	}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if r, _, err := pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return fmt.Errorf("RegisterClassEx: %v", err)
	}

	cfg, err := LoadConfig()
	w := &mainWindow{inst: inst, ctl: map[int]uintptr{}, labels: map[string]uintptr{}, cfg: cfg, dpi: 96}
	win = w
	switch {
	case err == nil:
		w.message = "Settings loaded from " + settingsPath()
	case errors.Is(err, os.ErrNotExist):
		w.message = "No settings yet."
	default:
		w.message = "Could not read settings: " + err.Error()
	}

	style := uintptr(wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox)
	hwnd, _, err := pCreateWindowEx.Call(wsExControlPar, uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(u16(windowTitle+" "+appVersion))), style,
		0x80000000, 0x80000000, 640, 480, 0, 0, inst, 0)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowEx: %v", err)
	}
	w.hwnd = hwnd
	if err := setWindowIcons(hwnd); err != nil {
		log.Printf("[WARN] window icon: %v", err)
	}
	w.dpi = windowDPI(hwnd)
	w.createFont()
	w.createControls()
	w.loadFields()
	w.layout()
	w.refreshStatus()
	pSetTimer.Call(hwnd, 1, 2000, 0)
	pShowWindow.Call(hwnd, swShow)
	pUpdateWindow.Call(hwnd)
	pSetFocus.Call(w.ctl[idHost])

	var m msgT
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if d, _, _ := pIsDialogMessage.Call(hwnd, uintptr(unsafe.Pointer(&m))); d != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

func windowDPI(hwnd uintptr) int {
	if pGetDpiForWindow.Find() == nil {
		if d, _, _ := pGetDpiForWindow.Call(hwnd); d != 0 {
			return int(d)
		}
	}
	dc, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(0, dc)
	d, _, _ := pGetDeviceCaps.Call(dc, logPixelsX)
	if d == 0 {
		return 96
	}
	return int(d)
}

func (w *mainWindow) createFont() {
	if w.font != 0 {
		pDeleteObject.Call(w.font)
	}
	height := -int32(9 * w.dpi / 72)
	for _, face := range []string{"Segoe UI", "Tahoma"} {
		f, _, _ := pCreateFont.Call(uintptr(height), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(u16(face))))
		if f != 0 {
			w.font = f
			return
		}
	}
}

func (w *mainWindow) child(class, text string, style uint32, ex uint32, id int) uintptr {
	h, _, _ := pCreateWindowEx.Call(uintptr(ex), uintptr(unsafe.Pointer(u16(class))), uintptr(unsafe.Pointer(u16(text))),
		uintptr(wsChild|wsVisible|wsClipSiblings|style), 0, 0, 10, 10, w.hwnd, uintptr(id), w.inst, 0)
	sendMsg(h, wmSetFont, w.font, 1)
	return h
}

func (w *mainWindow) label(key, text string) {
	w.labels[key] = w.child("STATIC", text, ssLeft|ssNoPrefix|ssCenterImage, 0, 0)
	w.order = append(w.order, key)
}

func (w *mainWindow) edit(id int, extra uint32) {
	w.ctl[id] = w.child("EDIT", "", wsTabStop|wsGroup|esAutoHScroll|extra, wsExClientEdge, id)
}

func (w *mainWindow) button(id int, text string, extra uint32) {
	w.ctl[id] = w.child("BUTTON", text, wsTabStop|wsGroup|extra, 0, id)
}

func (w *mainWindow) createControls() {
	w.label("host", "Host")
	w.edit(idHost, 0)
	w.label("port", "Port")
	w.edit(idPort, 0)
	w.label("user", "Username")
	w.edit(idUser, 0)
	w.label("auth", "Authentication")
	w.button(idAuthPw, "Password", bsAutoRadio)
	w.ctl[idAuthKey] = w.child("BUTTON", "Private key", bsAutoRadio|wsTabStop, 0, idAuthKey)
	w.label("password", "Password")
	w.edit(idPassword, esPassword)
	w.label("keyfile", "Private key file")
	w.edit(idKeyFile, 0)
	w.button(idBrowse, "Browse...", bsPushButton)
	w.label("passphrase", "Key passphrase")
	w.edit(idPassphrase, esPassword)
	w.label("remote", "Remote path")
	w.edit(idRemote, 0)
	w.label("drive", "Drive letter")
	w.ctl[idDrive] = w.child("COMBOBOX", "", wsTabStop|wsGroup|wsVScroll|cbsDropList, 0, idDrive)
	w.label("vlabel", "Volume label")
	w.edit(idLabel, 0)
	w.label("hostkey", "Host key")
	w.edit(idHostKey, esReadOnly)
	w.label("options", "Options")
	w.button(idStartup, startupText, bsAutoCheck)
	w.button(idTray, trayText, bsAutoCheck)
	w.ctl[idStatus] = w.child("STATIC", "", ssLeft|ssNoPrefix, 0, idStatus)
	w.button(idTest, "Test connection", bsPushButton)
	w.button(idApply, "Save && Apply", bsPushButton)
	w.button(idStop, "Stop", bsPushButton)
	w.button(idRemove, "Remove service", bsPushButton)
	w.button(idLog, "Open log", bsPushButton)
	w.button(idClose, "Close", bsPushButton)

	for c := 'D'; c <= 'Z'; c++ {
		sendMsg(w.ctl[idDrive], cbAddString, 0, uintptr(unsafe.Pointer(u16(string(c)+":"))))
	}
}

func (w *mainWindow) textWidth(s string) int32 {
	dc, _, _ := pGetDC.Call(w.hwnd)
	defer pReleaseDC.Call(w.hwnd, dc)
	old, _, _ := pSelectObject.Call(dc, w.font)
	defer pSelectObject.Call(dc, old)
	p := windows.StringToUTF16(s)
	var sz struct{ CX, CY int32 }
	pGetTextExtentPoint.Call(dc, uintptr(unsafe.Pointer(&p[0])), uintptr(len(p)-1), uintptr(unsafe.Pointer(&sz)))
	return sz.CX
}

func move(h uintptr, x, y, cx, cy int32) {
	pMoveWindow.Call(h, uintptr(x), uintptr(y), uintptr(cx), uintptr(cy), 1)
}

// layout positions every control and sizes the window to its content.
func (w *mainWindow) layout() {
	w.fitting = true
	defer func() { w.fitting = false }()
	pad, gap, rowH, lblW := w.px(14), w.px(8), w.px(24), w.px(118)
	clientW := w.px(600)
	x0 := pad + lblW
	fieldW := clientW - pad - x0
	btnW := func(s string) int32 { return w.textWidth(strings.ReplaceAll(s, "&&", "&")) + w.px(24) }
	y := pad
	row := func(key string) {
		move(w.labels[key], pad, y, lblW-gap, rowH)
	}

	row("host")
	portW := w.px(70)
	portLblW := w.textWidth("Port") + gap
	move(w.ctl[idHost], x0, y, fieldW-portW-portLblW-gap, rowH)
	move(w.labels["port"], x0+fieldW-portW-portLblW, y, portLblW, rowH)
	move(w.ctl[idPort], x0+fieldW-portW, y, portW, rowH)
	y += rowH + gap

	row("user")
	move(w.ctl[idUser], x0, y, fieldW, rowH)
	y += rowH + gap

	row("auth")
	r1 := w.textWidth("Password") + w.px(28)
	move(w.ctl[idAuthPw], x0, y, r1, rowH)
	move(w.ctl[idAuthKey], x0+r1+gap, y, w.textWidth("Private key")+w.px(28), rowH)
	y += rowH + gap

	row("password")
	move(w.ctl[idPassword], x0, y, fieldW, rowH)
	y += rowH + gap

	row("keyfile")
	bw := btnW("Browse...")
	move(w.ctl[idKeyFile], x0, y, fieldW-bw-gap, rowH)
	move(w.ctl[idBrowse], x0+fieldW-bw, y-w.px(1), bw, rowH+w.px(2))
	y += rowH + gap

	row("passphrase")
	move(w.ctl[idPassphrase], x0, y, fieldW, rowH)
	y += rowH + gap

	row("remote")
	move(w.ctl[idRemote], x0, y, fieldW, rowH)
	y += rowH + gap

	row("drive")
	comboW := w.px(70)
	move(w.ctl[idDrive], x0, y, comboW, w.px(240)) // height includes the drop-down list
	sendMsg(w.ctl[idDrive], cbSetDropWidth, uintptr(comboW), 0)
	vlW := w.textWidth("Volume label") + gap
	move(w.labels["vlabel"], x0+comboW+gap*2, y, vlW, rowH)
	move(w.ctl[idLabel], x0+comboW+gap*2+vlW, y, fieldW-comboW-gap*2-vlW, rowH)
	pSetWindowPos.Call(w.ctl[idDrive], hwndBottom, 0, 0, 0, 0, swpNoMove|swpNoSize)
	y += rowH + gap

	row("hostkey")
	move(w.ctl[idHostKey], x0, y, fieldW, rowH)
	y += rowH + gap

	row("options")
	c1 := w.textWidth(startupText) + w.px(28)
	move(w.ctl[idStartup], x0, y, c1, rowH)
	move(w.ctl[idTray], x0+c1+gap*2, y, w.textWidth(trayText)+w.px(28), rowH)
	y += rowH + gap*2

	// status: three lines of text
	lineH := w.px(16)
	move(w.ctl[idStatus], pad, y, clientW-2*pad, lineH*4)
	y += lineH*4 + gap

	// buttons: right aligned, width from label
	ids := []int{idTest, idApply, idStop, idRemove, idLog, idClose}
	names := []string{"Test connection", "Save && Apply", "Stop", "Remove service", "Open log", "Close"}
	total := int32(0)
	widths := make([]int32, len(ids))
	for i, n := range names {
		widths[i] = btnW(n)
		total += widths[i]
	}
	total += gap * int32(len(ids)-1)
	x := clientW - pad - total
	if x < pad {
		x = pad
	}
	bh := rowH + w.px(4)
	for i, id := range ids {
		move(w.ctl[id], x, y, widths[i], bh)
		x += widths[i] + gap
	}
	y += bh + pad

	rc := rect{0, 0, clientW, y}
	style := uintptr(wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox)
	pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), style, 0, wsExControlPar)
	pSetWindowPos.Call(w.hwnd, 0, 0, 0, uintptr(rc.Right-rc.Left), uintptr(rc.Bottom-rc.Top), swpNoMove|swpNoZOrder)
}

// --- fields <-> config -------------------------------------------------------

func (w *mainWindow) loadFields() {
	c := w.cfg
	setText(w.ctl[idHost], c.Host)
	setText(w.ctl[idPort], strconv.Itoa(c.Port))
	setText(w.ctl[idUser], c.User)
	setText(w.ctl[idKeyFile], c.KeyFile)
	setText(w.ctl[idRemote], c.RemotePath)
	setText(w.ctl[idLabel], c.VolumeLabel)
	setText(w.ctl[idHostKey], c.HostKey)
	setText(w.ctl[idPassword], "")
	setText(w.ctl[idPassphrase], "")
	cue := func(id int, saved bool) {
		t := ""
		if saved {
			t = "(saved - leave empty to keep)"
		}
		sendMsg(w.ctl[id], emSetCueBanner, 1, uintptr(unsafe.Pointer(u16(t))))
	}
	cue(idPassword, c.Password != "")
	cue(idPassphrase, c.Passphrase != "")
	if c.AuthMethod == "key" {
		sendMsg(w.ctl[idAuthKey], bmSetCheck, 1, 0)
		sendMsg(w.ctl[idAuthPw], bmSetCheck, 0, 0)
	} else {
		sendMsg(w.ctl[idAuthPw], bmSetCheck, 1, 0)
		sendMsg(w.ctl[idAuthKey], bmSetCheck, 0, 0)
	}
	setCheck(w.ctl[idStartup], c.StartWithWindows)
	setCheck(w.ctl[idTray], c.TrayIcon)
	letter := strings.ToUpper(c.DriveLetter)
	if len(letter) == 1 && letter[0] >= 'D' && letter[0] <= 'Z' {
		sendMsg(w.ctl[idDrive], cbSetCurSel, uintptr(letter[0]-'D'), 0)
	}
	w.updateAuthEnable()
}

func setCheck(h uintptr, on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	sendMsg(h, bmSetCheck, v, 0)
}

func isChecked(h uintptr) bool { return sendMsg(h, bmGetCheck, 0, 0) == 1 }

func (w *mainWindow) useKey() bool { return isChecked(w.ctl[idAuthKey]) }

func (w *mainWindow) updateAuthEnable() {
	k := w.useKey()
	enable(w.ctl[idPassword], !k)
	enable(w.ctl[idKeyFile], k)
	enable(w.ctl[idBrowse], k)
	enable(w.ctl[idPassphrase], k)
}

// gather builds a Config from the form, keeping saved secrets for empty fields.
func (w *mainWindow) gather() (Config, error) {
	c := w.cfg
	c.Host = strings.TrimSpace(getText(w.ctl[idHost]))
	port, err := strconv.Atoi(strings.TrimSpace(getText(w.ctl[idPort])))
	if err != nil {
		return c, errors.New("Port must be a number.")
	}
	c.Port = port
	c.User = strings.TrimSpace(getText(w.ctl[idUser]))
	c.RemotePath = strings.TrimSpace(getText(w.ctl[idRemote]))
	if len(c.RemotePath) > 1 {
		c.RemotePath = strings.TrimRight(c.RemotePath, "/")
	}
	c.VolumeLabel = strings.TrimSpace(getText(w.ctl[idLabel]))
	c.HostKey = strings.TrimSpace(getText(w.ctl[idHostKey]))
	c.StartWithWindows = isChecked(w.ctl[idStartup])
	c.TrayIcon = isChecked(w.ctl[idTray])
	if sel := sendMsg(w.ctl[idDrive], cbGetCurSel, 0, 0); int32(sel) >= 0 {
		c.DriveLetter = string(rune('D' + int(sel)))
	}
	if w.useKey() {
		c.AuthMethod = "key"
		kf := strings.TrimSpace(getText(w.ctl[idKeyFile]))
		if kf != "" && (kf != w.cfg.KeyFile || c.KeyData == "") {
			data, err := os.ReadFile(kf)
			if err != nil {
				return c, fmt.Errorf("Cannot read the key file: %v", err)
			}
			c.KeyData = string(data)
		}
		c.KeyFile = kf
		if p := getText(w.ctl[idPassphrase]); p != "" {
			c.Passphrase = p
		}
	} else {
		c.AuthMethod = "password"
		if p := getText(w.ctl[idPassword]); p != "" {
			c.Password = p
		}
	}
	return c, c.Validate()
}

// --- status ------------------------------------------------------------------

func (w *mainWindow) refreshStatus() {
	wf := winfspDir()
	wfs := "WinFsp: NOT INSTALLED - get it from https://winfsp.dev/rel/"
	if wf != "" {
		wfs = "WinFsp: installed (" + wf + ")"
	}
	st := queryService()
	drive := ""
	if l := w.cfg.DriveLetter; l != "" {
		if driveInUse(l) {
			drive = "   Drive " + l + ": present"
		} else {
			drive = "   Drive " + l + ": not mounted"
		}
	}
	setText(w.ctl[idStatus], wfs+"\r\nService: "+st.String()+drive+"\r\n"+w.message)
	enable(w.ctl[idStop], !w.busy && st.Installed && st.State != 1)
	enable(w.ctl[idRemove], !w.busy && st.Installed)
	enable(w.ctl[idTest], !w.busy)
	enable(w.ctl[idApply], !w.busy)
}

func (w *mainWindow) setMessage(s string) {
	w.message = s
	log.Printf("%s", s)
	w.refreshStatus()
}

func (w *mainWindow) setBusy(b bool, msg string) {
	w.busy = b
	w.setMessage(msg)
}

// --- actions -----------------------------------------------------------------

func (w *mainWindow) onTest() {
	c, err := w.gather()
	if err != nil {
		messageBox(w.hwnd, windowTitle, err.Error(), mbOK|mbIconWarning)
		return
	}
	w.setBusy(true, "Connecting to "+c.Addr()+" ...")
	go func() {
		msg, err := testConnection(c)
		post(func() {
			w.busy = false
			var hk *HostKeyError
			switch {
			case errors.As(err, &hk):
				w.setMessage("Host key needs confirmation.")
				if w.confirmHostKey(hk) {
					setText(w.ctl[idHostKey], hk.Fingerprint)
					w.onTest()
				}
			case err != nil:
				w.setMessage("Test failed: " + err.Error())
				messageBox(w.hwnd, windowTitle, "Connection test failed:\r\n\r\n"+err.Error(), mbOK|mbIconError)
			default:
				w.setMessage("Test OK. " + msg)
			}
		})
	}()
}

func (w *mainWindow) confirmHostKey(hk *HostKeyError) bool {
	if hk.Pinned == "" {
		return messageBox(w.hwnd, windowTitle, "The server presented this host key:\r\n\r\n"+hk.Fingerprint+
			"\r\n\r\nTrust it and pin it for this connection?", mbYesNo|mbIconInfo) == idYes
	}
	return messageBox(w.hwnd, windowTitle, "WARNING: the server host key has CHANGED.\r\n\r\nPinned:   "+hk.Pinned+
		"\r\nReceived: "+hk.Fingerprint+"\r\n\r\nThis can mean a man-in-the-middle attack. Accept the new key only if you know the server key was regenerated.\r\n\r\nAccept the new key?",
		mbYesNo|mbIconWarning|mbDefButton2) == idYes
}

func (w *mainWindow) onApply() {
	c, err := w.gather()
	if err != nil {
		messageBox(w.hwnd, windowTitle, err.Error(), mbOK|mbIconWarning)
		return
	}
	if c.HostKey == "" {
		messageBox(w.hwnd, windowTitle, "Run Test connection first to pin the server host key.", mbOK|mbIconWarning)
		return
	}
	st := queryService()
	if driveInUse(c.DriveLetter) && !(st.Installed && st.State == 4 && strings.EqualFold(c.DriveLetter, w.cfg.DriveLetter)) {
		if messageBox(w.hwnd, windowTitle, "Drive "+c.DriveLetter+": is already in use on this PC. The service will keep retrying until it is free.\r\n\r\nSave anyway?", mbYesNo|mbIconWarning) != idYes {
			return
		}
	}
	if err := SaveConfig(c); err != nil {
		messageBox(w.hwnd, windowTitle, "Cannot save settings:\r\n"+err.Error(), mbOK|mbIconError)
		return
	}
	w.cfg = c
	w.loadFields()
	if winfspDir() == "" {
		messageBox(w.hwnd, windowTitle, "Settings saved, but WinFsp is not installed.\r\n\r\nInstall WinFsp from https://winfsp.dev/rel/ - the service waits for it and mounts the drive once it is present.", mbOK|mbIconWarning)
	}
	w.setBusy(true, "Installing and starting the service ...")
	go func() {
		err := installOrRestart(c.StartWithWindows)
		var trayErr error
		if err == nil {
			if c.TrayIcon {
				trayErr = installTrayTask()
			} else {
				removeTrayTask()
				closeTray()
			}
		}
		post(func() {
			w.busy = false
			if err != nil {
				w.setMessage("Service error: " + err.Error())
				messageBox(w.hwnd, windowTitle, err.Error(), mbOK|mbIconError)
				return
			}
			boot := "runs at boot"
			if !c.StartWithWindows {
				boot = "starts manually (not at boot)"
			}
			msg := "Saved. Service " + serviceName + " " + boot + " from " + installedExePath() + ". Drive " + c.DriveLetter + ": appears in a few seconds."
			switch {
			case trayErr != nil:
				msg += " Tray icon: " + trayErr.Error()
			case c.TrayIcon:
				msg += " Tray icon starts at logon."
			default:
				msg += " Tray icon disabled."
			}
			w.setMessage(msg)
		})
	}()
}

func (w *mainWindow) runAsync(start string, fn func() error, done string) {
	w.setBusy(true, start)
	go func() {
		err := fn()
		post(func() {
			w.busy = false
			if err != nil {
				w.setMessage("Error: " + err.Error())
				return
			}
			w.setMessage(done)
		})
	}()
}

func (w *mainWindow) onBrowse() {
	buf := make([]uint16, 1024)
	copy(buf, windows.StringToUTF16(getText(w.ctl[idKeyFile])))
	filter := windows.StringToUTF16("Private keys (id_*, *.pem, *.key)\x00id_*;*.pem;*.key\x00All files\x00*.*\x00")
	initial := u16(os.Getenv("USERPROFILE") + `\.ssh`)
	ofn := openFileName{
		Owner:      w.hwnd,
		Filter:     &filter[0],
		File:       &buf[0],
		MaxFile:    uint32(len(buf)),
		InitialDir: initial,
		Title:      u16("Select SSH private key"),
		Flags:      0x00001000 | 0x00000800 | 0x00000008 | 0x00080000, // FILEMUSTEXIST|PATHMUSTEXIST|NOCHANGEDIR|EXPLORER
	}
	ofn.StructSize = uint32(unsafe.Sizeof(ofn))
	if r, _, _ := pGetOpenFileName.Call(uintptr(unsafe.Pointer(&ofn))); r != 0 {
		setText(w.ctl[idKeyFile], windows.UTF16ToString(buf))
	}
}

func (w *mainWindow) onCommand(id, code int) {
	switch id {
	case idAuthPw, idAuthKey:
		w.updateAuthEnable()
	case idBrowse:
		w.onBrowse()
	case idTest:
		w.onTest()
	case idApply:
		w.onApply()
	case idStop:
		w.runAsync("Stopping the service ...", stopService, "Service stopped; drive unmounted.")
	case idRemove:
		if messageBox(w.hwnd, windowTitle, "Stop and remove the "+serviceName+" service?\r\n\r\nSettings in "+dataDir()+" are kept.", mbYesNo|mbIconWarning) == idYes {
			w.runAsync("Removing the service ...", removeService, "Service removed. The drive will no longer mount at boot.")
		}
	case idLog:
		pShellExecute.Call(w.hwnd, uintptr(unsafe.Pointer(u16("open"))), uintptr(unsafe.Pointer(u16("notepad.exe"))),
			uintptr(unsafe.Pointer(u16(`"`+logPath()+`"`))), 0, swShow)
	case idClose, idCancel:
		w.close()
	}
	_ = code
}

// close leaves the tray icon running when it is enabled and the service is set up.
func (w *mainWindow) close() {
	if w.cfg.TrayIcon && queryService().Installed {
		if err := startTray(); err != nil {
			log.Printf("[WARN] start tray: %v", err)
		}
	}
	pDestroyWindow.Call(w.hwnd)
}

func wndProc(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	w := win
	if w == nil || w.hwnd == 0 {
		r, _, _ := pDefWindowProc.Call(hwnd, uintptr(msg), wp, lp)
		return r
	}
	switch msg {
	case wmCommand:
		w.onCommand(int(wp&0xFFFF), int(wp>>16))
		return 0
	case wmTimer:
		if !w.busy {
			w.refreshStatus()
		}
		return 0
	case wmUIQueue:
		for {
			select {
			case fn := <-uiq:
				fn()
			default:
				return 0
			}
		}
	case wmDpiChanged:
		w.dpi = int(wp & 0xFFFF)
		w.createFont()
		for _, h := range w.ctl {
			sendMsg(h, wmSetFont, w.font, 1)
		}
		for _, h := range w.labels {
			sendMsg(h, wmSetFont, w.font, 1)
		}
		sug := rectFromLParam(lp)
		pSetWindowPos.Call(hwnd, 0, uintptr(sug.Left), uintptr(sug.Top), 0, 0, swpNoSize|swpNoZOrder)
		w.layout()
		return 0
	case wmClose:
		w.close()
		return 0
	case wmDestroy:
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProc.Call(hwnd, uintptr(msg), wp, lp)
	return r
}

// rectFromLParam reads the RECT that Windows passes by pointer in lParam.
func rectFromLParam(lp uintptr) *rect {
	return (*rect)(*(*unsafe.Pointer)(unsafe.Pointer(&lp)))
}
