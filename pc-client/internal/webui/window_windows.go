package webui

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const uiWindowTitle = "ClipBridge"

var (
	uiUser32             = windows.NewLazySystemDLL("user32.dll")
	uiKernel32           = windows.NewLazySystemDLL("kernel32.dll")
	uiGdi32              = windows.NewLazySystemDLL("gdi32.dll")
	uiDwmapi             = windows.NewLazySystemDLL("dwmapi.dll")
	procUIFindWindow     = uiUser32.NewProc("FindWindowW")
	procUIShowWindow     = uiUser32.NewProc("ShowWindow")
	procUISetForeground  = uiUser32.NewProc("SetForegroundWindow")
	procUIRegisterClass  = uiUser32.NewProc("RegisterClassExW")
	procUICreateWindowEx = uiUser32.NewProc("CreateWindowExW")
	procUIDefWindowProc  = uiUser32.NewProc("DefWindowProcW")
	procUIGetMessage     = uiUser32.NewProc("GetMessageW")
	procUITranslateMsg   = uiUser32.NewProc("TranslateMessage")
	procUIDispatchMsg    = uiUser32.NewProc("DispatchMessageW")
	procUIPostQuit       = uiUser32.NewProc("PostQuitMessage")
	procUIGetSystemMet   = uiUser32.NewProc("GetSystemMetrics")
	procUILoadIcon       = uiUser32.NewProc("LoadIconW")
	procUILoadCursor     = uiUser32.NewProc("LoadCursorW")
	procUIUpdateWindow   = uiUser32.NewProc("UpdateWindow")
	procUIGetModuleH     = uiKernel32.NewProc("GetModuleHandleW")
	procUIGetStockObj    = uiGdi32.NewProc("GetStockObject")
	procDwmSetWindowAttr = uiDwmapi.NewProc("DwmSetWindowAttribute")
	procDwmExtendFrame   = uiDwmapi.NewProc("DwmExtendFrameIntoClientArea")
)

const (
	swShow                    = 5
	swRestore                 = 9
	wsOverlappedWindow        = 0x00CF0000
	smCxScreen                = 0
	smCyScreen                = 1
	idcArrow                  = 32512
	blackBrush                = 4
	wmDestroy                 = 0x0002
	wmMove                    = 0x0003
	wmSize                    = 0x0005
	wmActivate                = 0x0006
	dwmwaUseImmersiveDarkMode = 20
	dwmwaWindowCornerPref     = 33
	dwmwaSystemBackdropType   = 38
	dwmwcpRound               = 2
	dwmsbtTransientWindow     = 3 // Windows 11 原生 Acrylic：拖动时对背后壁纸与其他窗口做 GPU 实时模糊透传
)

type uiWndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type uiPoint struct{ x, y int32 }

type uiMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      uiPoint
}

type dwmMargins struct {
	left, right, top, bottom int32
}

var activeChromium *edge.Chromium

// FocusExistingWindow 查找已打开的 ClipBridge 独立窗口并置顶聚焦。
func FocusExistingWindow() bool {
	titlePtr, err := windows.UTF16PtrFromString(uiWindowTitle)
	if err != nil {
		return false
	}
	hwnd, _, _ := procUIFindWindow.Call(0, uintptr(unsafe.Pointer(titlePtr)))
	if hwnd == 0 {
		return false
	}
	procUIShowWindow.Call(hwnd, swRestore)
	procUISetForeground.Call(hwnd)
	return true
}

func isWindowsDarkMode() bool {
	k, err := registry.OpenKey(
		registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`,
		registry.QUERY_VALUE,
	)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("AppsUseLightTheme")
	if err != nil {
		return false
	}
	return v == 0
}

func applyDarkModeAttr(hwnd uintptr, darkMode bool) {
	if hwnd == 0 {
		return
	}
	var dark int32
	if darkMode {
		dark = 1
	}
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&dark)), unsafe.Sizeof(dark))
}

func applyLiquidGlassBackdrop(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	// 1. 将 DWM 玻璃帧延伸至整个客户区，使透明 WebView2 能直接透出底层实时模糊
	margins := dwmMargins{-1, -1, -1, -1}
	_, _, _ = procDwmExtendFrame.Call(hwnd, uintptr(unsafe.Pointer(&margins)))

	// 2. 默认跟随 Windows 11 深浅色模式（支持前端实时切换）
	applyDarkModeAttr(hwnd, isWindowsDarkMode())

	// 3. 强制 Windows 11 圆角
	var corner int32 = dwmwcpRound
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaWindowCornerPref, uintptr(unsafe.Pointer(&corner)), unsafe.Sizeof(corner))

	// 4. 开启 Windows 11 原生 Acrylic 实时毛玻璃材质（拖动窗口时 GPU 实时重绘背后画面）
	var backdrop int32 = dwmsbtTransientWindow
	_, _, _ = procDwmSetWindowAttr.Call(hwnd, dwmwaSystemBackdropType, uintptr(unsafe.Pointer(&backdrop)), unsafe.Sizeof(backdrop))
}

func isAllowedLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "localhost"
}

func uiWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmSize:
		if activeChromium != nil {
			activeChromium.Resize()
		}
		return 0
	case wmMove:
		if activeChromium != nil {
			_ = activeChromium.NotifyParentWindowPositionChanged()
		}
		return 0
	case wmActivate:
		if wParam != 0 && activeChromium != nil {
			activeChromium.Focus()
		}
		return 0
	case wmDestroy:
		procUIPostQuit.Call(0)
		return 0
	}
	r, _, _ := procUIDefWindowProc.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

// RunStandaloneWindow 在独立子进程中运行 Windows 11 实时液态玻璃 WebView2 窗口；关窗即退出，后台零残留内存。
func RunStandaloneWindow(targetURL string) {
	if !isAllowedLoopbackURL(targetURL) {
		return
	}
	if FocusExistingWindow() {
		return
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInst, _, _ := procUIGetModuleH.Call(0)
	clsName, _ := windows.UTF16PtrFromString("ClipBridgeGlassWnd")
	titlePtr, _ := windows.UTF16PtrFromString(uiWindowTitle)
	hIcon, _, _ := procUILoadIcon.Call(hInst, 1)
	hCursor, _, _ := procUILoadCursor.Call(0, idcArrow)
	hBlack, _, _ := procUIGetStockObj.Call(blackBrush)

	wc := uiWndClassEx{
		cbSize:        uint32(unsafe.Sizeof(uiWndClassEx{})),
		lpfnWndProc:   syscall.NewCallback(uiWndProc),
		hInstance:     hInst,
		hIcon:         hIcon,
		hIconSm:       hIcon,
		hCursor:       hCursor,
		hbrBackground: hBlack, // DWM 扩展帧下黑色画刷对应 Alpha=0 透明，缩放拖动零白闪
		lpszClassName: clsName,
	}
	procUIRegisterClass.Call(uintptr(unsafe.Pointer(&wc)))

	const winW, winH = 740, 760
	scrW, _, _ := procUIGetSystemMet.Call(smCxScreen)
	scrH, _, _ := procUIGetSystemMet.Call(smCyScreen)
	posX := (int32(scrW) - winW) / 2
	posY := (int32(scrH) - winH) / 2
	if posX < 0 {
		posX = 40
	}
	if posY < 0 {
		posY = 40
	}

	hwnd, _, _ := procUICreateWindowEx.Call(
		0,
		uintptr(unsafe.Pointer(clsName)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow,
		uintptr(posX), uintptr(posY), winW, winH,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
		return
	}

	applyLiquidGlassBackdrop(hwnd)
	procUIShowWindow.Call(hwnd, swShow)
	procUIUpdateWindow.Call(hwnd)
	procUISetForeground.Call(hwnd)

	chromium := edge.NewChromium()
	chromium.MessageCallback = func(msg string) {
		switch strings.Trim(strings.TrimSpace(msg), `"`) {
		case "theme:dark":
			applyDarkModeAttr(hwnd, true)
		case "theme:light":
			applyDarkModeAttr(hwnd, false)
		}
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		dp := filepath.Join(local, "ClipBridge", "WebView2")
		_ = os.MkdirAll(dp, 0o700)
		chromium.DataPath = dp
	}
	chromium.SetPermission(edge.CoreWebView2PermissionKindClipboardRead, edge.CoreWebView2PermissionStateAllow)

	if !chromium.Embed(hwnd) {
		// 未安装 WebView2 Runtime 时优雅回退系统浏览器
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
		return
	}
	activeChromium = chromium
	defer func() { activeChromium = nil }()

	// 关键：将 WebView2 默认背景设为完全透明（Alpha=0），透出 Windows 11 实时 Acrylic 液态玻璃
	if ctrl := chromium.GetController(); ctrl != nil {
		if c2 := ctrl.GetICoreWebView2Controller2(); c2 != nil {
			_ = c2.PutDefaultBackgroundColor(edge.COREWEBVIEW2_COLOR{A: 0, R: 0, G: 0, B: 0})
		}
	}
	if settings, err := chromium.GetSettings(); err == nil && settings != nil {
		_ = settings.PutAreDefaultContextMenusEnabled(false)
		_ = settings.PutAreDevToolsEnabled(false)
	}

	chromium.Resize()
	chromium.Navigate(targetURL)

	var m uiMsg
	for {
		ret, _, _ := procUIGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procUITranslateMsg.Call(uintptr(unsafe.Pointer(&m)))
		procUIDispatchMsg.Call(uintptr(unsafe.Pointer(&m)))
	}
}
