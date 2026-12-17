package main

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

//go:embed payload/ClipBridge.exe
var appBinary []byte

var (
	user32         = windows.NewLazySystemDLL("user32.dll")
	procMessageBox = user32.NewProc("MessageBoxW")
)

const (
	mbOK              = 0x00000000
	mbYesNo           = 0x00000004
	mbIconInformation = 0x00000040
	mbIconError       = 0x00000010
	idYes             = 6
)

func msgBox(title, text string, flags uintptr) int {
	tPtr, _ := windows.UTF16PtrFromString(title)
	mPtr, _ := windows.UTF16PtrFromString(text)
	ret, _, _ := procMessageBox.Call(0, uintptr(unsafe.Pointer(mPtr)), uintptr(unsafe.Pointer(tPtr)), flags)
	return int(ret)
}

func runHidden(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run()
}

func chooseInstallDir() string {
	if fi, err := os.Stat(`D:\`); err == nil && fi.IsDir() {
		return `D:\ClipBridge`
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		return filepath.Join(local, "ClipBridge")
	}
	return `C:\ClipBridge`
}

func createShortcut(lnkPath, targetPath, workDir, desc string) error {
	ps := fmt.Sprintf(
		`$s=(New-Object -ComObject WScript.Shell).CreateShortcut('%s');$s.TargetPath='%s';$s.WorkingDirectory='%s';$s.IconLocation='%s,0';$s.Description='%s';$s.Save()`,
		lnkPath, targetPath, workDir, targetPath, desc,
	)
	return runHidden("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", ps)
}

func main() {
	installDir := chooseInstallDir()
	exePath := filepath.Join(installDir, "ClipBridge.exe")

	confirm := msgBox(
		"ClipBridge 安装向导",
		fmt.Sprintf("即将安装 ClipBridge（全品牌 Android ↔ Windows 极简剪贴板同步与文件快传）：\n\n• 安装目录：%s\n• 自动创建桌面快捷方式与开始菜单快捷方式\n• 自动配置局域网防火墙（仅限 LocalSubnet）\n• 自动开启开机自启动\n\n是否立即安装？", installDir),
		mbYesNo|mbIconInformation,
	)
	if confirm != idYes {
		return
	}

	// 1. 停止旧进程
	_ = runHidden("taskkill", "/F", "/IM", "ClipBridge.exe")

	// 2. 写入主程序
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		msgBox("安装失败", "无法创建安装目录："+err.Error(), mbOK|mbIconError)
		return
	}
	if err := os.WriteFile(exePath, appBinary, 0o755); err != nil {
		msgBox("安装失败", "写入 ClipBridge.exe 失败（请确认旧程序已退出）："+err.Error(), mbOK|mbIconError)
		return
	}

	// 3. 创建桌面与开始菜单快捷方式
	userProfile := os.Getenv("USERPROFILE")
	desktopLnk := filepath.Join(userProfile, "Desktop", "ClipBridge.lnk")
	_ = createShortcut(desktopLnk, exePath, installDir, "ClipBridge 极简 WiFi 剪贴板同步")

	if appData := os.Getenv("APPDATA"); appData != "" {
		startMenu := filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "ClipBridge.lnk")
		_ = createShortcut(startMenu, exePath, installDir, "ClipBridge 极简 WiFi 剪贴板同步")
	}

	// 4. 配置局域网防火墙（仅限 LocalSubnet，绝不暴露公网）
	fwScript := `Remove-NetFirewallRule -DisplayName "ClipBridge Sync (WSS TCP 28474)" -ErrorAction SilentlyContinue;` +
		`Remove-NetFirewallRule -DisplayName "ClipBridge Discovery (UDP 28473)" -ErrorAction SilentlyContinue;` +
		`New-NetFirewallRule -DisplayName "ClipBridge Sync (WSS TCP 28474)" -Direction Inbound -Protocol TCP -LocalPort 28474 -RemoteAddress LocalSubnet -Profile Any -Action Allow | Out-Null;` +
		`New-NetFirewallRule -DisplayName "ClipBridge Discovery (UDP 28473)" -Direction Inbound -Protocol UDP -LocalPort 28473 -RemoteAddress LocalSubnet -Profile Any -Action Allow | Out-Null`
	_ = runHidden("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", fwScript)

	// 5. 写入开机自启动
	if k, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE); err == nil {
		_ = k.SetStringValue("ClipBridge", `"`+exePath+`"`)
		_ = k.Close()
	}

	// 6. 自动启动 ClipBridge.exe
	_ = exec.Command("explorer.exe", exePath).Start()

	msgBox(
		"ClipBridge 安装完成",
		fmt.Sprintf("✅ 安装成功！\n\n• 程序已安装至：%s\n• 已在桌面创建「ClipBridge」快捷方式\n• 已自动放行局域网防火墙并开启开机自启动\n\nClipBridge 已自动启动在右下角系统托盘（绿/灰小圆点）。", exePath),
		mbOK|mbIconInformation,
	)
}
