# ClipBridge Design System (Apple HIG)

> 用户明确偏好：Apple 原生极简设计，去 AI 味（零多余装饰、零 Emoji、平铺分组、克制配色、即时按下反馈）。

## 色彩规范
- **浅色画布**：`#F2F2F7`（iOS System Grouped Background）
- **卡片表面**：`#FFFFFF`（纯白，无厚重投影，必要时用 `0.5dp / 1px` `#E5E5EA` 极细分隔线）
- **深色模式（WebUI）**：画布 `#000000`，表面 `#1C1C1E`，分隔线 `#38383A`
- **主文本 / 次文本**：`#000000`（或 `#1D1D1F`） / `#8E8E93`
- **语义强调色**：
  - 主操作蓝：`#007AFF`
  - 在线状态绿：`#34C759`
  - 休眠 / 暂停琥珀：`#FF9500`
  - 破坏性红：`#FF3B30`

## 字号与排版（全页最多 4 档）
1. **大标题**：`28sp / 28px`，Bold，紧凑字距（`-0.02em`）
2. **主标题 / 状态**：`17sp / 17px`，SemiBold
3. **正文 / 按钮 / 列表项**：`15sp / 15px`，Regular / Medium
4. **辅助元信息（时间 / 来源）**：`12sp / 12px`，Regular，`#8E8E93`

## 圆角与间距
- 外层分组卡片：`16dp / 16px`
- 内层控件/输入框：`10dp / 10px`（内圆角 ≤ 外圆角 − 内边距）
- 分组之间优先靠留白（`16dp`）与底色区分，列表项之间使用极细左缩进分隔线。

## 交互与减法规则
- **零 Emoji**：正文、状态、按钮中严禁出现 `✅ / ⚠️ / ❌` 等 Emoji，状态仅用 `8dp` 语义圆点 + 清晰简短文字表达。
- **已配对自动收起设置**：主屏聚焦「状态 + 搜索 + 剪贴板历史」，配对与系统保活折叠在右上角「设置」入口内。
- **即时按下反馈**：按钮与列表项响应 `ACTION_DOWN` / `:active`（`scale(0.97)`，`100ms ease-out`），杜绝拖沓装饰动画。
- **状态栏与安全区（用户纠正）**：Android 15+ 默认 Edge-to-Edge，主容器必须通过 `ViewCompat.setOnApplyWindowInsetsListener` 动态加上 `systemBars() or displayCutout()` 的顶部/底部安全内边距，且顶部「设置」等可点击项触控热区不小于 `44dp`，防止顶到状态栏点不到。
- **桌面端液态玻璃（用户明确偏好）**：Windows 独立窗口采用 `DwmExtendFrameIntoClientArea(-1)` + `DWMWA_SYSTEMBACKDROP_TYPE = 3`（Windows 11 原生 GPU 实时 Acrylic 模糊）+ WebView2 全透明底板（`Alpha = 0`），拖动窗口时背后桌面与其他窗口 100% 实时模糊透传；表层卡片使用 Apple Liquid Glass 半透玻璃层、顶部折射亮边与鼠标实时高光追踪，且仅在独立子进程按需运行，关窗彻底释放内存。
