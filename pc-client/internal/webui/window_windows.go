package webui

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const uiWindowTitle = "ClipBridge"

var (
	uiUser32               = windows.NewLazySystemDLL("user32.dll")
	uiDwmapi               = windows.NewLazySystemDLL("dwmapi.dll")
	procUIFindWindow       = uiUser32.NewProc("FindWindowW")
	procUIShowWindow       = uiUser32.NewProc("ShowWindow")
	procUISetForeground    = uiUser32.NewProc("SetForegroundWindow")
	procDwmSetWindowAttr   = uiDwmapi.NewProc("DwmSetWindowAttribute")
)

const (
	swRestore                 = 9
	dwmwaUseImmersiveDarkMode = 20
)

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

func applyDarkTitleBar(hwnd uintptr) {
	if hwnd == 0 || !isWindowsDarkMode() {
		return
	}
	var dark int32 = 1
	_, _, _ = procDwmSetWindowAttr.Call(
		hwnd,
		dwmwaUseImmersiveDarkMode,
		uintptr(unsafe.Pointer(&dark)),
		unsafe.Sizeof(dark),
	)
}

func isAllowedLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "localhost"
}

// RunStandaloneWindow 在独立子进程中运行系统 WebView2 桌面窗口；关闭窗口即进程退出，后台零残留内存。
func RunStandaloneWindow(targetURL string) {
	if !isAllowedLoopbackURL(targetURL) {
		return
	}
	if FocusExistingWindow() {
		return
	}
	dataPath := ""
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		dataPath = filepath.Join(local, "ClipBridge", "WebView2")
		_ = os.MkdirAll(dataPath, 0o700)
	}
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  dataPath,
		WindowOptions: webview2.WindowOptions{
			Title:  uiWindowTitle,
			Width:  740,
			Height: 760,
			IconId: 1,
			Center: true,
		},
	})
	if w == nil {
		// 极少数未安装系统 WebView2 Runtime 的旧系统自动回退默认浏览器
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
		return
	}
	defer w.Destroy()
	applyDarkTitleBar(uintptr(w.Window()))
	w.SetTitle(uiWindowTitle)
	w.SetSize(740, 760, webview2.HintNone)
	w.Navigate(targetURL)
	w.Run()
}
