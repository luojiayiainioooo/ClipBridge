# ClipBridge Windows 防火墙局域网(LocalSubnet)一键放行脚本
# 请以管理员身份在 PowerShell 中运行一次即可
# 严格限定 RemoteAddress = LocalSubnet（仅限同一局域网设备访问，绝不向公网暴露，同时兼容 Windows 把家用 WiFi 识别为 Public 的情况）

$ErrorActionPreference = "Stop"

Write-Host "正在为 ClipBridge 配置 Windows 防火墙（仅限同一局域网 LocalSubnet）..." -ForegroundColor Cyan

Remove-NetFirewallRule -DisplayName "ClipBridge Sync (WSS TCP 28474)" -ErrorAction SilentlyContinue
Remove-NetFirewallRule -DisplayName "ClipBridge Discovery (UDP 28473)" -ErrorAction SilentlyContinue

New-NetFirewallRule `
    -DisplayName "ClipBridge Sync (WSS TCP 28474)" `
    -Direction Inbound `
    -Protocol TCP `
    -LocalPort 28474 `
    -RemoteAddress LocalSubnet `
    -Profile Any `
    -Action Allow | Out-Null

New-NetFirewallRule `
    -DisplayName "ClipBridge Discovery (UDP 28473)" `
    -Direction Inbound `
    -Protocol UDP `
    -LocalPort 28473 `
    -RemoteAddress LocalSubnet `
    -Profile Any `
    -Action Allow | Out-Null

Write-Host "✅ 配置完成！已仅向同一局域网（LocalSubnet）放行 TCP 28474 与 UDP 28473。" -ForegroundColor Green
