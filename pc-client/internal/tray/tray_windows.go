package tray

import (
	"context"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type Status int

const (
	StatusDisconnected Status = iota
	StatusConnected
	StatusPaused
)

type Callbacks struct {
	OnOpenPanel       func()
	OnOpenDownloads   func()
	OnStartPairing    func()
	OnTogglePause     func()
	OnToggleAutostart func()
	OnQuit            func()
	IsPaused          func() bool
	IsAutostart       func() bool
	StatusText        func() string
}

type Tray struct {
	cb             Callbacks
	mu             sync.Mutex
	hwnd           windows.Handle
	status         Status
	tip            string
	icons          map[Status]windows.Handle
	balloonTitle   string
	balloonBody    string
	onBalloonClick func()
}

const (
	wmApp               = 0x8000
	wmTrayIcon          = wmApp + 1
	wmUpdateStatus      = wmApp + 2
	wmShowBalloon       = wmApp + 3
	wmCommand           = 0x0111
	wmDestroy           = 0x0002
	wmLButtonDblClk     = 0x0203
	wmRButtonUp         = 0x0205
	ninBalloonUserClick = 0x0405
	nimAdd              = 0x00000000
	nimModify           = 0x00000001
	nimDelete           = 0x00000002
	nifMessage          = 0x00000001
	nifIcon             = 0x00000002
	nifTip              = 0x00000004
	nifInfo             = 0x00000010
	niifInfo            = 0x00000001
	mfString            = 0x00000000
	mfGrayed            = 0x00000001
	mfSeparator         = 0x00000800
	mfChecked           = 0x00000008
	tpmRightButton      = 0x0002
	tpmBottomAlign      = 0x0020
	cmdOpenPanel        = 1001
	cmdStartPairing     = 1002
	cmdTogglePause      = 1003
	cmdToggleAuto       = 1004
	cmdQuit             = 1005
	cmdOpenDownloads    = 1006
)

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	shell32              = windows.NewLazySystemDLL("shell32.dll")
	gdi32                = windows.NewLazySystemDLL("gdi32.dll")
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procRegisterClassEx  = user32.NewProc("RegisterClassExW")
	procCreateWindowEx   = user32.NewProc("CreateWindowExW")
	procDefWindowProc    = user32.NewProc("DefWindowProcW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procGetMessage       = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessage  = user32.NewProc("DispatchMessageW")
	procPostMessage      = user32.NewProc("PostMessageW")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	procAppendMenu       = user32.NewProc("AppendMenuW")
	procTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	procDestroyMenu      = user32.NewProc("DestroyMenu")
	procSetForegroundWnd = user32.NewProc("SetForegroundWindow")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procCreateIconInd    = user32.NewProc("CreateIconIndirect")
	procDestroyIcon      = user32.NewProc("DestroyIcon")
	procShellNotifyIcon  = shell32.NewProc("Shell_NotifyIconW")
	procCreateBitmap     = gdi32.NewProc("CreateBitmap")
	procDeleteObject     = gdi32.NewProc("DeleteObject")
	procRegisterWindowMsg = user32.NewProc("RegisterWindowMessageW")
	procFindWindow        = user32.NewProc("FindWindowW")
	procGetModuleHandle   = kernel32.NewProc("GetModuleHandleW")

	wmTaskbarCreated uint32
	wmShowPanel      uint32
	activeTray       *Tray
	activeMu         sync.Mutex
)

func registerWindowMsg(name string) uint32 {
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0
	}
	r, _, _ := procRegisterWindowMsg.Call(uintptr(unsafe.Pointer(ptr)))
	return uint32(r)
}

// NotifyRunningInstance 通知已在后台运行的 ClipBridge 实例打开控制面板。
func NotifyRunningInstance() {
	cls, err := windows.UTF16PtrFromString("ClipBridgeTrayWnd")
	if err != nil {
		return
	}
	hwnd, _, _ := procFindWindow.Call(uintptr(unsafe.Pointer(cls)), 0)
	if hwnd == 0 {
		return
	}
	msgID := registerWindowMsg("ClipBridgeShowPanel")
	if msgID != 0 {
		procPostMessage.Call(hwnd, uintptr(msgID), 0, 0)
	}
}

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     windows.Handle
	hIcon         windows.Handle
	hCursor       windows.Handle
	hbrBackground windows.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       windows.Handle
}

type point struct{ x, y int32 }

type msg struct {
	hwnd    windows.Handle
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconData struct {
	cbSize           uint32
	hWnd             windows.Handle
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            windows.Handle
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     windows.Handle
}

type iconInfo struct {
	fIcon    int32
	xHotspot uint32
	yHotspot uint32
	hbmMask  windows.Handle
	hbmColor windows.Handle
}

func New(cb Callbacks) *Tray {
	return &Tray{
		cb:     cb,
		status: StatusDisconnected,
		tip:    "ClipBridge · 等待安卓设备连入 WiFi",
		icons:  make(map[Status]windows.Handle),
	}
}

func createDotIcon(r, g, b byte) windows.Handle {
	const sz = 16
	colorBits := make([]byte, sz*sz*4)
	maskBits := make([]byte, sz*sz/8)
	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			dx := float64(x) - 7.5
			dy := float64(y) - 7.5
			idx := (y*sz + x) * 4
			if dx*dx+dy*dy <= 36.0 {
				colorBits[idx] = b
				colorBits[idx+1] = g
				colorBits[idx+2] = r
				colorBits[idx+3] = 255
			} else {
				maskBits[y*2+(x/8)] |= 1 << (7 - (x % 8))
			}
		}
	}
	// 保留位图字节切片生命周期直到 CreateBitmap 返回
	hColor, _, _ := procCreateBitmap.Call(sz, sz, 1, 32, uintptr(unsafe.Pointer(&colorBits[0])))
	hMask, _, _ := procCreateBitmap.Call(sz, sz, 1, 1, uintptr(unsafe.Pointer(&maskBits[0])))
	runtime.KeepAlive(colorBits)
	runtime.KeepAlive(maskBits)
	ii := iconInfo{fIcon: 1, hbmMask: windows.Handle(hMask), hbmColor: windows.Handle(hColor)}
	hIcon, _, _ := procCreateIconInd.Call(uintptr(unsafe.Pointer(&ii)))
	procDeleteObject.Call(hColor)
	procDeleteObject.Call(hMask)
	return windows.Handle(hIcon)
}

func (t *Tray) UpdateStatus(st Status, tooltip string) {
	t.mu.Lock()
	t.status = st
	if tooltip != "" {
		t.tip = tooltip
	}
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		procPostMessage.Call(uintptr(hwnd), wmUpdateStatus, 0, 0)
	}
}

// ShowBalloon displays a native Windows system tray notification balloon.
func (t *Tray) ShowBalloon(title, body string, onClick func()) {
	t.mu.Lock()
	t.balloonTitle = title
	t.balloonBody = body
	t.onBalloonClick = onClick
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		procPostMessage.Call(uintptr(hwnd), wmShowBalloon, 0, 0)
	}
}

func (t *Tray) applyBalloon() {
	t.mu.Lock()
	title := t.balloonTitle
	body := t.balloonBody
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd == 0 {
		return
	}
	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifInfo
	nid.dwInfoFlags = niifInfo
	u16Title, _ := windows.UTF16FromString(title)
	for i := 0; i < len(u16Title) && i < len(nid.szInfoTitle)-1; i++ {
		nid.szInfoTitle[i] = u16Title[i]
	}
	u16Body, _ := windows.UTF16FromString(body)
	for i := 0; i < len(u16Body) && i < len(nid.szInfo)-1; i++ {
		nid.szInfo[i] = u16Body[i]
	}
	procShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (t *Tray) applyNotifyIcon(action uint32) {
	t.mu.Lock()
	st := t.status
	tip := t.tip
	hwnd := t.hwnd
	hIcon := t.icons[st]
	t.mu.Unlock()

	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTrayIcon
	nid.hIcon = hIcon
	u16, _ := windows.UTF16FromString(tip)
	for i := 0; i < len(u16) && i < len(nid.szTip)-1; i++ {
		nid.szTip[i] = u16[i]
	}
	procShellNotifyIcon.Call(uintptr(action), uintptr(unsafe.Pointer(&nid)))
}

func (t *Tray) showMenu() {
	hMenu, _, _ := procCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer procDestroyMenu.Call(hMenu)

	statusStr := "状态: 等待连接"
	if t.cb.StatusText != nil {
		statusStr = t.cb.StatusText()
	}
	appendItem := func(flags uintptr, id uintptr, text string) {
		var ptr uintptr
		if text != "" {
			u16, _ := windows.UTF16PtrFromString(text)
			ptr = uintptr(unsafe.Pointer(u16))
		}
		procAppendMenu.Call(hMenu, flags, id, ptr)
	}
	appendItem(mfString|mfGrayed, 0, statusStr)
	appendItem(mfSeparator, 0, "")
	appendItem(mfString, cmdOpenPanel, "打开历史与配对面板")
	appendItem(mfString, cmdOpenDownloads, "打开文件下载目录")
	appendItem(mfString, cmdStartPairing, "开启配对模式 (120秒)")
	pauseLabel := "暂停同步"
	if t.cb.IsPaused != nil && t.cb.IsPaused() {
		pauseLabel = "恢复同步"
	}
	appendItem(mfString, cmdTogglePause, pauseLabel)
	autoFlags := uintptr(mfString)
	if t.cb.IsAutostart != nil && t.cb.IsAutostart() {
		autoFlags |= mfChecked
	}
	appendItem(autoFlags, cmdToggleAuto, "开机自启动")
	appendItem(mfSeparator, 0, "")
	appendItem(mfString, cmdQuit, "退出 ClipBridge")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWnd.Call(uintptr(t.hwnd))
	procTrackPopupMenu.Call(hMenu, tpmRightButton|tpmBottomAlign, uintptr(pt.x), uintptr(pt.y), 0, uintptr(t.hwnd), 0)
}

func trayWndProc(hwnd windows.Handle, m uint32, wParam, lParam uintptr) uintptr {
	activeMu.Lock()
	t := activeTray
	activeMu.Unlock()
	if t == nil {
		ret, _, _ := procDefWindowProc.Call(uintptr(hwnd), uintptr(m), wParam, lParam)
		return ret
	}
	if wmTaskbarCreated != 0 && m == wmTaskbarCreated {
		t.applyNotifyIcon(nimAdd)
		return 0
	}
	if wmShowPanel != 0 && m == wmShowPanel {
		if t.cb.OnOpenPanel != nil {
			go t.cb.OnOpenPanel()
		}
		return 0
	}
	switch m {
	case wmTrayIcon:
		switch uint32(lParam) {
		case wmLButtonDblClk:
			if t.cb.OnOpenPanel != nil {
				go t.cb.OnOpenPanel()
			}
		case wmRButtonUp:
			t.showMenu()
		case ninBalloonUserClick:
			t.mu.Lock()
			cb := t.onBalloonClick
			t.mu.Unlock()
			if cb != nil {
				go cb()
			}
		}
		return 0
	case wmUpdateStatus:
		t.applyNotifyIcon(nimModify)
		return 0
	case wmShowBalloon:
		t.applyBalloon()
		return 0
	case wmCommand:
		switch int(wParam & 0xffff) {
		case cmdOpenPanel:
			if t.cb.OnOpenPanel != nil {
				go t.cb.OnOpenPanel()
			}
		case cmdOpenDownloads:
			if t.cb.OnOpenDownloads != nil {
				go t.cb.OnOpenDownloads()
			}
		case cmdStartPairing:
			if t.cb.OnStartPairing != nil {
				go t.cb.OnStartPairing()
			}
		case cmdTogglePause:
			if t.cb.OnTogglePause != nil {
				go t.cb.OnTogglePause()
			}
		case cmdToggleAuto:
			if t.cb.OnToggleAutostart != nil {
				go t.cb.OnToggleAutostart()
			}
		case cmdQuit:
			if t.cb.OnQuit != nil {
				go t.cb.OnQuit()
			}
			procPostQuitMessage.Call(0)
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProc.Call(uintptr(hwnd), uintptr(m), wParam, lParam)
	return ret
}

func (t *Tray) Run(ctx context.Context) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	t.icons[StatusDisconnected] = createDotIcon(148, 163, 184)
	t.icons[StatusConnected] = createDotIcon(16, 185, 129)
	t.icons[StatusPaused] = createDotIcon(245, 158, 11)
	defer func() {
		for _, ic := range t.icons {
			if ic != 0 {
				procDestroyIcon.Call(uintptr(ic))
			}
		}
	}()

	wmTaskbarCreated = registerWindowMsg("TaskbarCreated")
	wmShowPanel = registerWindowMsg("ClipBridgeShowPanel")

	hInst, _, _ := procGetModuleHandle.Call(0)
	className, _ := windows.UTF16PtrFromString("ClipBridgeTrayWnd")
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     windows.Handle(hInst),
		lpszClassName: className,
	}
	procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))

	activeMu.Lock()
	activeTray = t
	activeMu.Unlock()
	defer func() {
		activeMu.Lock()
		activeTray = nil
		activeMu.Unlock()
	}()

	hwnd, _, err := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(className)), 0, 0, 0, 0, 0, 0, 0, hInst, 0)
	if hwnd == 0 {
		return err
	}
	t.mu.Lock()
	t.hwnd = windows.Handle(hwnd)
	t.mu.Unlock()
	t.applyNotifyIcon(nimAdd)
	defer func() {
		var nid notifyIconData
		nid.cbSize = uint32(unsafe.Sizeof(nid))
		nid.hWnd = windows.Handle(hwnd)
		nid.uID = 1
		procShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		procDestroyWindow.Call(hwnd)
	}()

	go func() {
		<-ctx.Done()
		procPostMessage.Call(hwnd, wmDestroy, 0, 0)
	}()

	var m msg
	for {
		ret, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}
