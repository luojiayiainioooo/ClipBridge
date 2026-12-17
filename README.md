# ClipBridge

> 轻量、零臃肿、纯局域网加密的 **全品牌 Android 手机/平板 ↔ Windows** WiFi 自动剪贴板同步与文件秒传工具。

专为替代臃肿、动辄断连、捆绑 AI 组件的厂商互传软件而生：**不限品牌（小米/红米、OPPO/一加/真我、vivo/iQOO、三星、荣耀、魅族、原生/类原生 Android 10–17 手机与平板均可使用）**。只要连入同一 WiFi 即可毫秒级自动重连，离家断 WiFi 自动深度休眠省电；支持文字与图片双向实时同步、**无限制历史记录与全文搜索**，以及原生系统分享面板一键直传文件到电脑下载目录。

---

## 核心特性

- **极简轻量 & 离家自动深度休眠**
  - Windows 端：纯 Go 原生编译单文件（~7.9 MB，常驻内存 ~16 MB，零 CGO / 零 Electron / 零 AI 插件），支持单实例防重复（双击快捷方式自动呼出面板）与托盘自动恢复。
  - Android 端：原生 Kotlin + Apple HIG 极简界面（~1.9 MB，后台常驻内存仅 ~12 MB），无广告、无云端中转。
  - **离家省电休眠**：断开 WiFi 时自动停止重连循环与后台监听进程，进入零耗电休眠；回到家连入 WiFi 自动秒唤醒重连。
- **WiFi 出现即秒连（三层自动发现引擎）**
  - Layer 1：上次 IP 直连快路径（WiFi 切回实测 ~500ms 自动恢复）
  - Layer 2：局域网 UDP 广播探测（端口 `28473`）
  - Layer 3：mDNS (`_clipbridge._tcp.local.`) 服务发现
- **双向剪贴板同步（文字 + 图片）**
  - Windows 原生 `AddClipboardFormatListener` 事件监听，零轮询、不抢占/不锁死 `Ctrl+V`。
  - Android 支持 **Root (`su 1000` 原生事件守护)** 与 **Shizuku** 双引擎后台无感监听（适配 Android 15–17 / HyperOS），也支持非特权手动发送降级模式。
- **无限制持久化历史 + 双端实时搜索**
  - PC 端：`%APPDATA%\ClipBridge\history.jsonl` 持久化 + 图片按需磁盘加载，Web 控制台支持关键词实时搜索、类型筛选（全部/文字/图片）与分页浏览。
  - Android 端：内置原生 SQLite 数据库，无条数上限，首页支持实时搜索历史内容与来源设备。
- **原生级「分享文件到电脑」**
  - 在相册、微信、文件管理、WPS 等任意 App 中点击系统 **分享 → `发送到电脑 (ClipBridge)`**。
  - 透明无闪屏接管，通过前台服务流式上传（64KB 缓冲，大视频不 OOM），支持多图/多文件批量发送与通知栏进度条。
  - Windows 端自动保存到系统**下载目录**（同名自动追加 `(1)` 防覆写），收到后弹出原生托盘气泡通知，点击直接定位文件。
- **零信任局域网安全设计**
  - 全程 TLS 1.3 + 自签证书 SHA-256 指纹锁定（Certificate Pinning），防局域网中间人。
  - 120 秒单次配对窗口（6 位配对码 + 证书指纹核对 + 5 次失败锁定）。
  - 每次 WebSocket / 文件上传请求均采用 HMAC-SHA256 签名 + ±30s 时间窗 + Nonce 防重放。
  - 防火墙默认仅放行 `LocalSubnet`（局域网子网），绝不暴露公网。

---

## 与传统厂商互传对比

| 对比维度 | ClipBridge | 传统厂商互传（如小米互传 / 澎湃互联） |
| :--- | :--- | :--- |
| 安装体积 | PC ~7.5 MB + Android ~1.8 MB | 数百 MB（捆绑跨屏/AI 等常驻组件） |
| 断线自动重连 | WiFi 接入三层发现，~500ms 秒连 | 常需手动开关或重启服务 |
| 剪贴板历史 | **无限制条数** + 双端全文搜索 | 仅保留最近少量记录，不支持搜索 |
| 文件直传电脑 | 系统分享面板直传 → 自动入下载目录 + 原生弹窗 | 依赖厂商私有服务与蓝牙唤醒 |
| 隐私与账号 | 100% 局域网端到端加密，**无需登录账号** | 强制登录云账号 |

---

## 快速安装

前往 [Releases](../../releases) 页面下载最新成品：

1. **Windows 端**：运行 `ClipBridge-Setup.exe`（一键安装至 `D:\ClipBridge\`，自动配置局域网防火墙、桌面快捷方式与开机自启），或直接运行单文件 `ClipBridge.exe`。
2. **Android 端**：安装 `ClipBridge-release.apk`。
3. **首次配对**：
   - 在 Windows 右下角托盘右键点击 **开启配对模式 (120秒)**；
   - 打开手机端 ClipBridge，点击 **自动搜索正在配对的电脑**，核对安全指纹后输入 6 位配对码即可完成绑定。
   - 在澎湃 OS / MIUI 上建议点击 App 内的 **电池无限制** 与 **允许自启动**，并按需授权 Root 或 Shizuku 开启后台无感剪贴板监听。

---

## 项目结构

```text
clip-bridge/
├── pc-client/                 # Windows Go 原生托盘客户端 & 安装程序
│   ├── cmd/clipbridge/        # 主程序入口与图标资源
│   ├── cmd/installer/         # UAC 一键安装器
│   └── internal/
│       ├── auth/              # TLS 证书、配对窗口、HMAC 防重放鉴权
│       ├── clipboard/         # Win32 剪贴板事件监听与 PNG/DIB 编解码
│       ├── config/            # 配置持久化、Windows 下载目录解析、开机自启
│       ├── discovery/         # UDP 广播 & 纯 Go mDNS 服务发现
│       ├── history/           # 无限持久化历史 (JSONL) 与全文搜索
│       ├── server/            # TLS WSS 同步服务 & 流式文件上传端点
│       ├── tray/              # Win32 托盘图标、菜单与原生气泡通知
│       └── webui/             # 127.0.0.1 本地安全控制台 (搜索 / 配对 / 文件)
├── android-app/               # Android Kotlin 原生客户端
│   └── app/src/main/java/com/clipbridge/app/
│       ├── clip/              # Root (su 1000) / Shizuku 剪贴板监听与写入
│       ├── data/              # AppPrefs、加密工具、SQLite 无限历史库
│       ├── net/               # 局域网发现、TLS Pinning WSS 与流式文件上传
│       ├── service/           # 前台保活服务、WiFi 监听与开机自启广播
│       └── ui/                # 主界面（历史搜索）与透明分享接收器
├── docs/protocol.md           # 局域网通信与安全协议规范
└── scripts/                   # 辅助脚本（防火墙配置等）
```

---

## 从源码构建

### Windows PC 端（Go 1.23+）

```powershell
cd pc-client
go test -p 1 -count=1 ./...
go build -p 1 -ldflags="-s -w -H=windowsgui" -o ..\dist\ClipBridge.exe ./cmd/clipbridge
```

### Android 端（JDK 21 + Android SDK）

```powershell
cd android-app
gradle testDebugUnitTest assembleRelease --no-daemon
```

---

## 开源协议

本项目基于 [MIT License](LICENSE) 开源。
