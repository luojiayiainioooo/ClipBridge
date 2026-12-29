package tray

import (
	"context"
	"math"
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

// createBrandTrayIcon 绘制 32x32 蓝青紫液态玻璃双桥托盘图标 + 右下角连接状态圆点。
func createBrandTrayIcon(dotR, dotG, dotB byte) windows.Handle {
	const sz = 32
	colorBits := make([]byte, sz*sz*4)
	maskBits := make([]byte, sz*sz/8)

	clamp01 := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	lerp := func(a, b, t float64) float64 { return a + (b-a)*t }
	segDist := func(px, py, ax, ay, bx, by float64) float64 {
		vx, vy := bx-ax, by-ay
		wx, wy := px-ax, py-ay
		l2 := vx*vx + vy*vy
		if l2 <= 1e-6 {
			return math.Hypot(px-ax, py-ay)
		}
		t := clamp01((wx*vx + wy*vy) / l2)
		return math.Hypot(px-(ax+t*vx), py-(ay+t*vy))
	}
	quadDist := func(px, py, x0, y0, cx, cy, x1, y1 float64) float64 {
		best := 999.0
		lx, ly := x0, y0
		for i := 1; i <= 16; i++ {
			t := float64(i) / 16.0
			u := 1.0 - t
			nx := u*u*x0 + 2*u*t*cx + t*t*x1
			ny := u*u*y0 + 2*u*t*cy + t*t*y1
			if d := segDist(px, py, lx, ly, nx, ny); d < best {
				best = d
			}
			lx, ly = nx, ny
		}
		return best
	}

	const margin = 1.8
	const rx = 7.6
	const x0, y0, x1, y1 = margin, margin, sz - margin, sz - margin
	const halfW = (x1 - x0) * 0.5
	const cx0, cy0 = (x0 + x1) * 0.5, (y0 + y1) * 0.5

	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			px := float64(x) + 0.5
			py := float64(y) + 0.5
			idx := (y*sz + x) * 4

			// 圆角方标 SDF
			qx := math.Abs(px-cx0) - (halfW - rx)
			qy := math.Abs(py-cy0) - (halfW - rx)
			d := math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - rx

			var rf, gf, bf, af float64
			if d < 1.0 {
				af = clamp01(0.5 - d)
				t := clamp01(((px - x0) + (py - y0)) / (2.0 * (x1 - x0)))
				if t < 0.52 {
					u := t / 0.52
					rf = lerp(14, 10, u)
					gf = lerp(165, 132, u)
					bf = lerp(233, 255, u)
				} else {
					u := (t - 0.52) / 0.48
					rf = lerp(10, 94, u)
					gf = lerp(132, 92, u)
					bf = lerp(255, 230, u)
				}
				nx := (px - x0) / (x1 - x0)
				ny := (py - y0) / (y1 - y0)
				// 顶部液态玻璃高光
				if ny >= 0.04 && ny <= 0.52 && nx >= 0.07 && nx <= 0.93 {
					gloss := math.Pow(clamp01((0.52-ny)/0.48), 1.3) * 0.42
					rf = lerp(rf, 255, gloss)
					gf = lerp(gf, 255, gloss)
					bf = lerp(bf, 255, gloss)
				}
				// 折射白边
				if d >= -1.35 && d <= 0.4 {
					rim := clamp01(1.0 - math.Abs(d+0.55)/0.9)
					ra := rim * 0.52
					rf = lerp(rf, 255, ra)
					gf = lerp(gf, 255, ra)
					bf = lerp(bf, 255, ra)
				}
				// 居中双桥互传符号（与 App Logo 同几何）
				gd := quadDist(px, py, 8.0, 14.0, 16.0, 7.6, 23.6, 13.4)
				if d2 := segDist(px, py, 20.4, 10.7, 24.0, 13.4); d2 < gd {
					gd = d2
				}
				if d2 := segDist(px, py, 24.0, 13.4, 20.4, 15.8); d2 < gd {
					gd = d2
				}
				if d2 := quadDist(px, py, 24.0, 18.4, 16.0, 24.8, 8.4, 19.0); d2 < gd {
					gd = d2
				}
				if d2 := segDist(px, py, 11.6, 16.8, 8.0, 19.0); d2 < gd {
					gd = d2
				}
				if d2 := segDist(px, py, 8.0, 19.0, 11.6, 21.6); d2 < gd {
					gd = d2
				}
				if d2 := math.Hypot(px-16.0, py-16.2) - 0.5; d2 < gd {
					gd = d2
				}
				gCov := clamp01(1.45 - gd)
				if gCov > 0 {
					rf = lerp(rf, 255, gCov)
					gf = lerp(gf, 255, gCov)
					bf = lerp(bf, 255, gCov)
				}
			}

			// 右下角状态光点（带细边框清晰辨识在线/暂停/离线）
			dd := math.Hypot(px-25.2, py-25.2)
			if dd <= 5.8 {
				ringCov := clamp01(5.8 - dd)
				dotCov := clamp01(4.2 - dd)
				if ringCov > 0 {
					rf = lerp(rf, 14, ringCov*0.85)
					gf = lerp(gf, 20, ringCov*0.85)
					bf = lerp(bf, 36, ringCov*0.85)
					if ringCov > af {
						af = ringCov
					}
				}
				if dotCov > 0 {
					rf = lerp(rf, float64(dotR), dotCov)
					gf = lerp(gf, float64(dotG), dotCov)
					bf = lerp(bf, float64(dotB), dotCov)
					af = 1.0
				}
			}

			if af > 0.02 {
				colorBits[idx] = byte(math.Round(bf * af))
				colorBits[idx+1] = byte(math.Round(gf * af))
				colorBits[idx+2] = byte(math.Round(rf * af))
				colorBits[idx+3] = byte(math.Round(af * 255))
			} else {
				maskBits[y*(sz/8)+(x/8)] |= 1 << (7 - (x % 8))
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

	t.icons[StatusDisconnected] = createBrandTrayIcon(148, 163, 184)
	t.icons[StatusConnected] = createBrandTrayIcon(48, 209, 88)
	t.icons[StatusPaused] = createBrandTrayIcon(245, 158, 11)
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
