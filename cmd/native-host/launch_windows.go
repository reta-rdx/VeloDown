//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	coinitApartmentThreaded = 0x2
	coinitDisableOle1DDE    = 0x4
)

var (
	shell32NativeHost    = windows.NewLazySystemDLL("shell32.dll")
	ole32NativeHost      = windows.NewLazySystemDLL("ole32.dll")
	procShellExecuteWake = shell32NativeHost.NewProc("ShellExecuteW")
	procCoInitWake       = ole32NativeHost.NewProc("CoInitializeEx")
	procCoUninitWake     = ole32NativeHost.NewProc("CoUninitialize")
)

func shellExecuteWake(exePath, dir string) bool {
	okCh := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		hr, _, _ := procCoInitWake.Call(0, uintptr(coinitApartmentThreaded|coinitDisableOle1DDE))
		if hr == 0 || hr == 1 { // S_OK or S_FALSE
			defer procCoUninitWake.Call()
		}

		verbPtr, err1 := syscall.UTF16PtrFromString("open")
		filePtr, err2 := syscall.UTF16PtrFromString(exePath)
		dirPtr, err3 := syscall.UTF16PtrFromString(dir)
		if err1 != nil || err2 != nil || err3 != nil {
			okCh <- false
			return
		}
		r, _, _ := procShellExecuteWake.Call(
			0,
			uintptr(unsafe.Pointer(verbPtr)),
			uintptr(unsafe.Pointer(filePtr)),
			0,
			uintptr(unsafe.Pointer(dirPtr)),
			1, // SW_SHOWNORMAL
		)
		runtime.KeepAlive(verbPtr)
		runtime.KeepAlive(filePtr)
		runtime.KeepAlive(dirPtr)
		okCh <- r > 32
	}()
	return <-okCh
}

// launchDesktopDetached spawns velodown.exe outside Chrome/Edge's Native Messaging Job Object
// (which carries JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE on Windows) so closing the native host pipe
// or exiting the browser never kills the desktop downloader (R11-01 / R12-04).
func launchDesktopDetached(exePath string) error {
	dir := filepath.Dir(exePath)

	// Primary path: break away from Chrome/Edge Native Messaging Job Object explicitly.
	cmd := exec.Command(exePath)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB | windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
		return nil
	}

	// Fallback 1: STA COM + ShellExecuteW when a restrictive policy disallows CREATE_BREAKAWAY_FROM_JOB.
	if shellExecuteWake(exePath, dir) {
		return nil
	}

	// Fallback 2: detached process group without breakaway flag.
	cmd2 := exec.Command(exePath)
	cmd2.Dir = dir
	cmd2.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd2.Start(); err != nil {
		return fmt.Errorf("launch desktop failed: %w", err)
	}
	_ = cmd2.Process.Release()
	return nil
}
