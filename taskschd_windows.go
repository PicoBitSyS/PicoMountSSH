//go:build windows

package main

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Task Scheduler 2.0 through COM (taskschd.h): no schtasks.exe child process
// and no task XML written to disk.

const (
	taskCreateOrUpdate   = 6
	taskLogonInteractive = 3
	hrFileNotFound       = 0x80070002

	// IUnknown (0-2) + IDispatch (3-6) come first in every vtable.
	tsGetFolder    = 7  // ITaskService
	tsConnect      = 10 // ITaskService
	tfGetTask      = 13 // ITaskFolder
	tfDeleteTask   = 15 // ITaskFolder
	tfRegisterTask = 16 // ITaskFolder
	rtGetEnabled   = 10 // IRegisteredTask
	rtRun          = 12 // IRegisteredTask
	rtGetXML       = 20 // IRegisteredTask
)

var (
	oleaut32dll        = windows.NewLazySystemDLL("oleaut32.dll")
	sysAllocString     = oleaut32dll.NewProc("SysAllocString")
	sysFreeString      = oleaut32dll.NewProc("SysFreeString")
	clsidTaskScheduler = mustGUID("0F87369F-A4E5-4CFC-BD3E-73E6154572DD")
	iidTaskService     = mustGUID("2FABA4C7-4DA9-4013-9697-20CC3FD40F85")
)

// variant is an empty VARIANT; on amd64 VARIANT arguments are passed by pointer.
type variant struct{ _ [24]byte }

type hresultError uint32

func (h hresultError) Error() string { return fmt.Sprintf("HRESULT 0x%08X", uint32(h)) }

func comCall(obj unsafe.Pointer, method uintptr, args ...uintptr) error {
	hr, _, _ := syscall.SyscallN(comMethod(obj, method), append([]uintptr{uintptr(obj)}, args...)...)
	if int32(uint32(hr)) < 0 {
		return hresultError(uint32(hr))
	}
	return nil
}

func newBSTR(s string) uintptr {
	p, _ := windows.UTF16PtrFromString(s)
	b, _, _ := sysAllocString.Call(uintptr(unsafe.Pointer(p)))
	return b
}

func freeBSTR(b uintptr) {
	if b != 0 {
		sysFreeString.Call(b)
	}
}

// withTaskFolder connects to the local Task Scheduler and passes the root folder to fn.
func withTaskFolder(fn func(folder unsafe.Pointer) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	uninit, err := initCOM()
	if err != nil {
		return err
	}
	if uninit {
		defer coUninitialize.Call()
	}
	var svc unsafe.Pointer
	hr, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidTaskScheduler)), 0, clsctxInproc,
		uintptr(unsafe.Pointer(&iidTaskService)), uintptr(unsafe.Pointer(&svc)))
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("create TaskScheduler: %w", hresultError(uint32(hr)))
	}
	defer releaseCOM(svc)
	var v [4]variant
	if err := comCall(svc, tsConnect, uintptr(unsafe.Pointer(&v[0])), uintptr(unsafe.Pointer(&v[1])),
		uintptr(unsafe.Pointer(&v[2])), uintptr(unsafe.Pointer(&v[3]))); err != nil {
		return fmt.Errorf("connect TaskScheduler: %w", err)
	}
	root := newBSTR(`\`)
	defer freeBSTR(root)
	var folder unsafe.Pointer
	if err := comCall(svc, tsGetFolder, root, uintptr(unsafe.Pointer(&folder))); err != nil {
		return fmt.Errorf("task folder: %w", err)
	}
	defer releaseCOM(folder)
	return fn(folder)
}

// getTask returns the registered task, or nil if it does not exist.
func getTask(folder unsafe.Pointer, name string) (unsafe.Pointer, error) {
	n := newBSTR(name)
	defer freeBSTR(n)
	var task unsafe.Pointer
	err := comCall(folder, tfGetTask, n, uintptr(unsafe.Pointer(&task)))
	if h, ok := err.(hresultError); ok && h == hrFileNotFound {
		return nil, nil
	}
	return task, err
}

func taskEnabled(task unsafe.Pointer) bool {
	var on int16 // VARIANT_BOOL
	return comCall(task, rtGetEnabled, uintptr(unsafe.Pointer(&on))) == nil && on != 0
}

func taskXML(task unsafe.Pointer) string {
	var b *uint16
	if comCall(task, rtGetXML, uintptr(unsafe.Pointer(&b))) != nil || b == nil {
		return ""
	}
	defer freeBSTR(uintptr(unsafe.Pointer(b)))
	return windows.UTF16PtrToString(b)
}

func registerTask(folder unsafe.Pointer, name, xml string) (unsafe.Pointer, error) {
	n, x := newBSTR(name), newBSTR(xml)
	defer freeBSTR(n)
	defer freeBSTR(x)
	var v [3]variant
	var task unsafe.Pointer
	err := comCall(folder, tfRegisterTask, n, x, taskCreateOrUpdate,
		uintptr(unsafe.Pointer(&v[0])), uintptr(unsafe.Pointer(&v[1])), taskLogonInteractive,
		uintptr(unsafe.Pointer(&v[2])), uintptr(unsafe.Pointer(&task)))
	return task, err
}

func runTask(task unsafe.Pointer) error {
	var params variant
	var running unsafe.Pointer
	if err := comCall(task, rtRun, uintptr(unsafe.Pointer(&params)), uintptr(unsafe.Pointer(&running))); err != nil {
		return err
	}
	releaseCOM(running)
	return nil
}

func deleteTask(folder unsafe.Pointer, name string) error {
	n := newBSTR(name)
	defer freeBSTR(n)
	err := comCall(folder, tfDeleteTask, n, 0)
	if h, ok := err.(hresultError); ok && h == hrFileNotFound {
		return nil
	}
	return err
}
