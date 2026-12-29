//go:build windows

package tray

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmDestroy     = 0x0002
	wmCommand     = 0x0111
	wmUser        = 0x0400
	wmTrayIcon    = wmUser + 42
	wmUpdateTip   = wmUser + 43
	wmLButtonUp   = 0x0202
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205
	wmClose       = 0x0010

	nimAdd        = 0x00000000
	nimModify     = 0x00000001
	nimDelete     = 0x00000002
	nifMessage    = 0x00000001
	nifIcon       = 0x00000002
	nifTip        = 0x00000004

	imageIcon     = 1
	lrLoadFromFile = 0x00000010
	lrDefaultSize  = 0x00000040

	mfString      = 0x00000000
	mfSeparator   = 0x00000800
	tpmRightAlign = 0x0008
	tpmBottomAlign = 0x0020
	tpmRightButton = 0x0002

	cmdShowWindow = 1001
	cmdNewTask    = 1002
	cmdPauseAll   = 1003
	cmdResumeAll  = 1004
	cmdQuit       = 1005
)

var (
	user32DLL             = windows.NewLazySystemDLL("user32.dll")
	shell32DLL            = windows.NewLazySystemDLL("shell32.dll")
	kernel32DLL           = windows.NewLazySystemDLL("kernel32.dll")
	procGetModuleHandleW      = kernel32DLL.NewProc("GetModuleHandleW")
	procRegisterWindowMsgW    = user32DLL.NewProc("RegisterWindowMessageW")
	procRegisterClassExW      = user32DLL.NewProc("RegisterClassExW")
	procCreateWindowExW   = user32DLL.NewProc("CreateWindowExW")
	procDefWindowProcW    = user32DLL.NewProc("DefWindowProcW")
	procGetMessageW       = user32DLL.NewProc("GetMessageW")
	procTranslateMessage  = user32DLL.NewProc("TranslateMessage")
	procDispatchMessageW  = user32DLL.NewProc("DispatchMessageW")
	procPostQuitMessage   = user32DLL.NewProc("PostQuitMessage")
	procPostMessageW      = user32DLL.NewProc("PostMessageW")
	procDestroyWindow     = user32DLL.NewProc("DestroyWindow")
	procLoadImageW        = user32DLL.NewProc("LoadImageW")
	procDestroyIcon       = user32DLL.NewProc("DestroyIcon")
	procCreatePopupMenu   = user32DLL.NewProc("CreatePopupMenu")
	procAppendMenuW       = user32DLL.NewProc("AppendMenuW")
	procDestroyMenu       = user32DLL.NewProc("DestroyMenu")
	procTrackPopupMenu    = user32DLL.NewProc("TrackPopupMenu")
	procGetCursorPos      = user32DLL.NewProc("GetCursorPos")
	procSetForegroundWnd  = user32DLL.NewProc("SetForegroundWindow")
	procShellNotifyIconW  = shell32DLL.NewProc("Shell_NotifyIconW")
)

type wndClassExW struct {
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

type point struct {
	X, Y int32
}

type msg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
}

type Actions struct {
	OnShow      func()
	OnNewTask   func()
	OnPauseAll  func()
	OnResumeAll func()
	OnQuit      func()
}

type Tray struct {
	mu               sync.Mutex
	hwnd             uintptr
	hIcon            uintptr
	wmTaskbarCreated atomic.Uint32
	dataDir          string
	actions          Actions
	lastTip          string
	stopped          bool
	done             chan struct{}
}

var (
	globalTrayMu sync.Mutex
	globalTray   *Tray
)

func Start(dataDir string, actions Actions) *Tray {
	t := &Tray{
		dataDir: dataDir,
		actions: actions,
		done:    make(chan struct{}),
	}
	globalTrayMu.Lock()
	globalTray = t
	globalTrayMu.Unlock()

	go t.runLoop()
	return t
}

// addNotifyIcon snapshots state under t.mu and invokes Shell_NotifyIconW STRICTLY OUTSIDE t.mu
// so synchronous Win32 cross-process SendMessage reentrancy into trayWndProc can never deadlock.
func (t *Tray) addNotifyIcon() {
	t.mu.Lock()
	hwnd := t.hwnd
	hIcon := t.hIcon
	tip := t.lastTip
	stopped := t.stopped
	t.mu.Unlock()

	if hwnd == 0 || stopped {
		return
	}
	if tip == "" {
		tip = "VeloDown 下载器 - 运行中"
	}
	nid := notifyIconDataW{
		CbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
		HWnd:             hwnd,
		UID:              1,
		UFlags:           nifMessage | nifIcon | nifTip,
		UCallbackMessage: wmTrayIcon,
		HIcon:            hIcon,
	}
	copyUTF16(nid.SzTip[:], tip)
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

// applyTooltipUpdate runs exclusively on the tray OS thread in response to wmUpdateTip.
func (t *Tray) applyTooltipUpdate() {
	t.mu.Lock()
	hwnd := t.hwnd
	tip := t.lastTip
	stopped := t.stopped
	t.mu.Unlock()

	if hwnd == 0 || stopped {
		return
	}
	nid := notifyIconDataW{
		CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})),
		HWnd:   hwnd,
		UID:    1,
		UFlags: nifTip,
	}
	copyUTF16(nid.SzTip[:], tip)
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

func (t *Tray) UpdateTooltip(tip string) {
	t.mu.Lock()
	hwnd := t.hwnd
	stopped := t.stopped
	if stopped || hwnd == 0 || tip == t.lastTip {
		t.mu.Unlock()
		return
	}
	t.lastTip = tip
	t.mu.Unlock()

	// Post non-blockingly to the tray thread so statsLoop()/Shutdown() never block on explorer.exe.
	procPostMessageW.Call(hwnd, wmUpdateTip, 0, 0)
}

func (t *Tray) Stop() {
	t.mu.Lock()
	if t.stopped {
		done := t.done
		t.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	t.stopped = true
	hwnd := t.hwnd
	done := t.done
	t.mu.Unlock()

	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
	if done != nil {
		<-done
	}
}

func (t *Tray) runLoop() {
	defer close(t.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Register TaskbarCreated BEFORE CreateWindowExW and store via atomic.Uint32 so
	// trayWndProc can check it lock-free on every Win32 message without ever touching t.mu.
	tbMsgName, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	tbMsgID, _, _ := procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(tbMsgName)))
	runtime.KeepAlive(tbMsgName)
	t.wmTaskbarCreated.Store(uint32(tbMsgID))

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("VeloDownTrayWindowClass")
	wndName, _ := syscall.UTF16PtrFromString("VeloDownTray")

	wc := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   syscall.NewCallback(trayWndProc),
		Instance:  hInst,
		ClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	runtime.KeepAlive(&wc)
	runtime.KeepAlive(className)

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(wndName)),
		0, 0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	runtime.KeepAlive(className)
	runtime.KeepAlive(wndName)
	if hwnd == 0 {
		return
	}

	// Write ICO file once into dataDir and load as HICON
	icoPath := filepath.Join(t.dataDir, "velodown.ico")
	_ = os.MkdirAll(t.dataDir, 0o755)
	_ = os.WriteFile(icoPath, RenderAppIconICO(), 0o644)
	icoPtr, _ := syscall.UTF16PtrFromString(icoPath)
	hIcon, _, _ := procLoadImageW.Call(
		0,
		uintptr(unsafe.Pointer(icoPtr)),
		imageIcon,
		32, 32,
		lrLoadFromFile|lrDefaultSize,
	)
	runtime.KeepAlive(icoPtr)

	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		if hIcon != 0 {
			procDestroyIcon.Call(hIcon)
		}
		procDestroyWindow.Call(hwnd)
		return
	}
	t.hwnd = hwnd
	t.hIcon = hIcon
	t.lastTip = "VeloDown 下载器 - 运行中"
	t.mu.Unlock()

	// Add notify icon strictly OUTSIDE t.mu to prevent Win32 SendMessage reentrancy deadlock.
	t.addNotifyIcon()

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		runtime.KeepAlive(&m)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		runtime.KeepAlive(&m)
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		runtime.KeepAlive(&m)
	}

	// Single-threaded teardown on the tray OS thread after message loop exits.
	t.mu.Lock()
	t.hwnd = 0
	t.hIcon = 0
	t.mu.Unlock()

	if hIcon != 0 {
		procDestroyIcon.Call(hIcon)
	}
}

func trayWndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	globalTrayMu.Lock()
	t := globalTray
	globalTrayMu.Unlock()

	// Lock-free TaskbarCreated check: restores tray icon after explorer.exe restart without
	// ever holding t.mu across Shell_NotifyIconW.
	if t != nil && message != 0 {
		if tbID := t.wmTaskbarCreated.Load(); tbID != 0 && message == tbID {
			t.addNotifyIcon()
			return 0
		}
	}

	switch message {
	case wmUpdateTip:
		if t != nil {
			t.applyTooltipUpdate()
		}
		return 0
	case wmTrayIcon:
		switch uint32(lParam) {
		case wmLButtonUp:
			if t != nil && t.actions.OnShow != nil {
				go t.actions.OnShow()
			}
		case wmRButtonUp:
			showContextMenu(hwnd)
		}
		return 0
	case wmCommand:
		cmd := uint32(wParam & 0xFFFF)
		globalTrayMu.Lock()
		t := globalTray
		globalTrayMu.Unlock()
		if t != nil {
			switch cmd {
			case cmdShowWindow:
				if t.actions.OnShow != nil {
					go t.actions.OnShow()
				}
			case cmdNewTask:
				if t.actions.OnNewTask != nil {
					go t.actions.OnNewTask()
				}
			case cmdPauseAll:
				if t.actions.OnPauseAll != nil {
					go t.actions.OnPauseAll()
				}
			case cmdResumeAll:
				if t.actions.OnResumeAll != nil {
					go t.actions.OnResumeAll()
				}
			case cmdQuit:
				if t.actions.OnQuit != nil {
					go t.actions.OnQuit()
				}
			}
		}
		return 0
	case wmClose:
		// Delete the notify icon BEFORE DestroyWindow while hwnd is still valid.
		nid := notifyIconDataW{
			CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})),
			HWnd:   hwnd,
			UID:    1,
		}
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		runtime.KeepAlive(&nid)
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return ret
}

func showContextMenu(hwnd uintptr) {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	addItem := func(id uintptr, label string) {
		p, _ := syscall.UTF16PtrFromString(label)
		procAppendMenuW.Call(hMenu, mfString, id, uintptr(unsafe.Pointer(p)))
		runtime.KeepAlive(p)
	}
	addItem(cmdShowWindow, "打开 VeloDown 主界面")
	addItem(cmdNewTask, "新建下载任务...")
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	addItem(cmdPauseAll, "全部暂停")
	addItem(cmdResumeAll, "全部继续")
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	addItem(cmdQuit, "退出 VeloDown")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	runtime.KeepAlive(&pt)
	procSetForegroundWnd.Call(hwnd)
	procTrackPopupMenu.Call(
		hMenu,
		tpmRightAlign|tpmBottomAlign|tpmRightButton,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		hwnd,
		0,
	)
	// Per MSDN TrackPopupMenu requirements, post WM_NULL so clicking outside dismisses the menu reliably.
	procPostMessageW.Call(hwnd, 0, 0, 0)
}

func copyUTF16(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	clean := strings.ReplaceAll(s, "\x00", "")
	u := utf16.Encode([]rune(clean))
	maxUnits := len(dst) - 1
	if len(u) > maxUnits {
		u = u[:maxUnits]
		// Never leave an unpaired UTF-16 high surrogate (0xD800..0xDBFF) at the truncation boundary (R14-23).
		if len(u) > 0 && u[len(u)-1] >= 0xD800 && u[len(u)-1] <= 0xDBFF {
			u = u[:len(u)-1]
		}
	}
	n := copy(dst, u)
	dst[n] = 0
}
