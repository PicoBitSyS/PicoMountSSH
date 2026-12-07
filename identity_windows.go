//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	shortcutName = "PicoMountSSH.lnk"
	windowIconID = 1
	clsctxInproc = 1
	coinitSTA    = 2
	stgmReadWrite = 2
	imageIcon    = 1
	lrShared     = 0x8000
	wmSetIcon    = 0x0080
	iconSmall    = 0
	iconBig      = 1
)

var (
	shell32                    = windows.NewLazySystemDLL("shell32.dll")
	user32dll                  = windows.NewLazySystemDLL("user32.dll")
	kernel32dll                = windows.NewLazySystemDLL("kernel32.dll")
	ole32dll                   = windows.NewLazySystemDLL("ole32.dll")
	setAUMID                   = shell32.NewProc("SetCurrentProcessExplicitAppUserModelID")
	loadImageW                 = user32dll.NewProc("LoadImageW")
	sendMessageW               = user32dll.NewProc("SendMessageW")
	getModuleHandleW           = kernel32dll.NewProc("GetModuleHandleW")
	coInitializeEx             = ole32dll.NewProc("CoInitializeEx")
	coUninitialize             = ole32dll.NewProc("CoUninitialize")
	coCreateInstance           = ole32dll.NewProc("CoCreateInstance")
	clsidShellLink             = mustGUID("00021401-0000-0000-C000-000000000046")
	iidShellLink               = mustGUID("000214F9-0000-0000-C000-000000000046")
	iidPersistFile             = mustGUID("0000010B-0000-0000-C000-000000000046")
	iidPropertyStore           = mustGUID("886D8EEB-8CF2-4446-8D02-CDBA1DBDCF99")
	aumidPropertyFormat        = mustGUID("9F4C2855-9F79-4B39-A8D0-E1D42DE1D5F3")
)

type propertyKey struct {
	FormatID windows.GUID
	ID       uint32
}

type propVariant struct {
	ValueType uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	Pointer   uintptr
}

func initIdentity(production bool) error {
	id, err := windows.UTF16PtrFromString(appUserModelID)
	if err != nil {
		return err
	}
	hr, _, callErr := setAUMID.Call(uintptr(unsafe.Pointer(id)))
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("set AppUserModelID: %w", callErr)
	}
	if !production {
		return nil
	}
	return registerShortcuts()
}

func setWindowIcons(hwnd uintptr) error {
	module, _, err := getModuleHandleW.Call(0)
	if module == 0 {
		return fmt.Errorf("get module handle: %w", err)
	}
	large, _, largeErr := loadImageW.Call(module, windowIconID, imageIcon, 32, 32, lrShared)
	if large == 0 {
		return fmt.Errorf("load large icon: %w", largeErr)
	}
	small, _, smallErr := loadImageW.Call(module, windowIconID, imageIcon, 16, 16, lrShared)
	if small == 0 {
		return fmt.Errorf("load small icon: %w", smallErr)
	}
	sendMessageW.Call(hwnd, wmSetIcon, iconBig, large)
	sendMessageW.Call(hwnd, wmSetIcon, iconSmall, small)
	return nil
}

func registerShortcuts() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return errors.New("APPDATA is not set")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	uninit, err := initCOM()
	if err != nil {
		return err
	}
	if uninit {
		defer coUninitialize.Call()
	}
	programs := filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs")
	if err := os.MkdirAll(programs, 0o755); err != nil {
		return err
	}
	if err := writeShortcut(filepath.Join(programs, shortcutName), exe); err != nil {
		return err
	}
	pinned := filepath.Join(appData, "Microsoft", "Internet Explorer", "Quick Launch", "User Pinned")
	stampShortcuts(filepath.Join(pinned, "TaskBar"), exe)
	stampShortcuts(filepath.Join(pinned, "ImplicitAppShortcuts"), exe)
	return nil
}

func initCOM() (bool, error) {
	hr, _, _ := coInitializeEx.Call(0, coinitSTA)
	if uint32(hr) == 0x80010106 {
		return false, nil
	}
	if int32(uint32(hr)) < 0 {
		return false, fmt.Errorf("CoInitializeEx HRESULT 0x%08X", uint32(hr))
	}
	return true, nil
}

func writeShortcut(shortcutPath, exePath string) error {
	link, err := newShellLink()
	if err != nil {
		return err
	}
	defer releaseCOM(link)
	if err := setLinkString(link, 20, exePath); err != nil {
		return err
	}
	if err := setLinkString(link, 9, filepath.Dir(exePath)); err != nil {
		return err
	}
	if err := setLinkString(link, 7, windowTitle); err != nil {
		return err
	}
	iconPath, _ := windows.UTF16PtrFromString(exePath)
	hr, _, _ := syscall.SyscallN(comMethod(link, 17), uintptr(link), uintptr(unsafe.Pointer(iconPath)), 0)
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("set shortcut icon HRESULT 0x%08X", uint32(hr))
	}
	if err := setShortcutAppID(link); err != nil {
		return err
	}
	return saveLink(link, shortcutPath)
}

func stampShortcuts(root, exePath string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".lnk") {
			return nil
		}
		target, err := shortcutTarget(path)
		if err != nil || !samePath(target, exePath) {
			return nil
		}
		_ = writeShortcut(path, exePath)
		return nil
	})
}

func shortcutTarget(path string) (string, error) {
	link, err := newShellLink()
	if err != nil {
		return "", err
	}
	defer releaseCOM(link)
	if err := loadLink(link, path); err != nil {
		return "", err
	}
	buf := make([]uint16, windows.MAX_PATH)
	hr, _, _ := syscall.SyscallN(comMethod(link, 3), uintptr(link), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if int32(uint32(hr)) < 0 {
		return "", fmt.Errorf("read shortcut HRESULT 0x%08X", uint32(hr))
	}
	return windows.UTF16ToString(buf), nil
}

func newShellLink() (unsafe.Pointer, error) {
	var link unsafe.Pointer
	hr, _, _ := coCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidShellLink)),
		0,
		clsctxInproc,
		uintptr(unsafe.Pointer(&iidShellLink)),
		uintptr(unsafe.Pointer(&link)),
	)
	if int32(uint32(hr)) < 0 {
		return nil, fmt.Errorf("create ShellLink HRESULT 0x%08X", uint32(hr))
	}
	return link, nil
}

func setLinkString(link unsafe.Pointer, method uintptr, value string) error {
	p, err := windows.UTF16PtrFromString(value)
	if err != nil {
		return err
	}
	hr, _, _ := syscall.SyscallN(comMethod(link, method), uintptr(link), uintptr(unsafe.Pointer(p)))
	runtime.KeepAlive(p)
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("HRESULT 0x%08X", uint32(hr))
	}
	return nil
}

func setShortcutAppID(link unsafe.Pointer) error {
	store, err := queryInterface(link, &iidPropertyStore)
	if err != nil {
		return err
	}
	defer releaseCOM(store)
	id, err := windows.UTF16PtrFromString(appUserModelID)
	if err != nil {
		return err
	}
	key := propertyKey{FormatID: aumidPropertyFormat, ID: 5}
	value := propVariant{ValueType: 31, Pointer: uintptr(unsafe.Pointer(id))}
	hr, _, _ := syscall.SyscallN(comMethod(store, 6), uintptr(store), uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&value)))
	runtime.KeepAlive(id)
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("set AppUserModelID HRESULT 0x%08X", uint32(hr))
	}
	hr, _, _ = syscall.SyscallN(comMethod(store, 7), uintptr(store))
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("commit AppUserModelID HRESULT 0x%08X", uint32(hr))
	}
	return nil
}

func saveLink(link unsafe.Pointer, path string) error {
	persist, err := queryInterface(link, &iidPersistFile)
	if err != nil {
		return err
	}
	defer releaseCOM(persist)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	hr, _, _ := syscall.SyscallN(comMethod(persist, 6), uintptr(persist), uintptr(unsafe.Pointer(p)), 1)
	runtime.KeepAlive(p)
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("save shortcut HRESULT 0x%08X", uint32(hr))
	}
	return nil
}

func loadLink(link unsafe.Pointer, path string) error {
	persist, err := queryInterface(link, &iidPersistFile)
	if err != nil {
		return err
	}
	defer releaseCOM(persist)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	hr, _, _ := syscall.SyscallN(comMethod(persist, 5), uintptr(persist), uintptr(unsafe.Pointer(p)), stgmReadWrite)
	runtime.KeepAlive(p)
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("load shortcut HRESULT 0x%08X", uint32(hr))
	}
	return nil
}

func queryInterface(object unsafe.Pointer, iid *windows.GUID) (unsafe.Pointer, error) {
	var result unsafe.Pointer
	hr, _, _ := syscall.SyscallN(comMethod(object, 0), uintptr(object), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&result)))
	if int32(uint32(hr)) < 0 {
		return nil, fmt.Errorf("QueryInterface HRESULT 0x%08X", uint32(hr))
	}
	return result, nil
}

func releaseCOM(object unsafe.Pointer) {
	if object != nil {
		syscall.SyscallN(comMethod(object, 2), uintptr(object))
	}
}

func comMethod(object unsafe.Pointer, index uintptr) uintptr {
	vtable := *(**[32]uintptr)(object)
	return vtable[index]
}

func samePath(left, right string) bool {
	a, e1 := filepath.Abs(left)
	b, e2 := filepath.Abs(right)
	return e1 == nil && e2 == nil && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func mustGUID(value string) windows.GUID {
	if !strings.HasPrefix(value, "{") {
		value = "{" + value + "}"
	}
	g, err := windows.GUIDFromString(value)
	if err != nil {
		panic(err)
	}
	return g
}
