package com.clipbridge.app.ui

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.AlertDialog
import android.content.ComponentCallbacks2
import android.content.ComponentName
import android.content.Intent
import android.content.pm.PackageManager
import android.content.res.Configuration
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.ColorFilter
import android.graphics.LinearGradient
import android.graphics.Paint
import android.graphics.Path
import android.graphics.PixelFormat
import android.graphics.RadialGradient
import android.graphics.RectF
import android.graphics.Shader
import android.graphics.Typeface
import android.graphics.drawable.Drawable
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.text.Editable
import android.text.TextUtils
import android.text.TextWatcher
import android.util.LruCache
import android.view.Gravity
import android.view.MotionEvent
import android.view.View
import android.view.ViewGroup
import android.widget.EditText
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import com.clipbridge.app.BuildConfig
import com.clipbridge.app.clip.ClipboardWriter
import com.clipbridge.app.data.AppPrefs
import com.clipbridge.app.data.CryptoUtil
import com.clipbridge.app.data.EchoGuard
import com.clipbridge.app.data.HistoryItem
import com.clipbridge.app.data.HistoryStore
import com.clipbridge.app.net.FileUploader
import com.clipbridge.app.net.LanDiscoverer
import com.clipbridge.app.net.PendingUpload
import com.clipbridge.app.net.SyncWebSocketClient
import com.clipbridge.app.net.pairWithPC
import com.clipbridge.app.service.ServiceStatus
import com.clipbridge.app.service.SyncForegroundService
import com.clipbridge.app.service.TransferIslandNotifier
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONObject
import rikka.shizuku.Shizuku
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class MainActivity : Activity() {

    private val uiScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    // 缩略图 LruCache（上限 4 MB，使用 RGB_565 减半内存；退后台/销毁时自动清空）。
    private val thumbCache = object : LruCache<String, Bitmap>(4 * 1024 * 1024) {
        override fun sizeOf(key: String, value: Bitmap): Int = value.byteCount
    }
    private var uiAttached = false
    private var keepAliveForExternalFlow = false

    private var isDarkMode: Boolean = false
    private var currentFilterType: String = "all"
    private var COLOR_BG = Color.parseColor("#EEF2FA")
    private var COLOR_SURFACE = Color.argb(175, 255, 255, 255)
    private var COLOR_GLASS_BORDER = Color.argb(215, 255, 255, 255)
    private var COLOR_FIELD = Color.argb(150, 255, 255, 255)
    private var COLOR_SEPARATOR = Color.argb(30, 60, 60, 67)
    private var COLOR_TEXT_PRIMARY = Color.parseColor("#111114")
    private var COLOR_TEXT_SECONDARY = Color.argb(155, 28, 28, 34)
    private var COLOR_BLUE = Color.parseColor("#007AFF")
    private var COLOR_CYAN = Color.parseColor("#0EA5E9")
    private var COLOR_INDIGO = Color.parseColor("#5856D6")
    private var COLOR_GREEN = Color.parseColor("#28B84D")
    private var COLOR_ORANGE = Color.parseColor("#F59E0B")
    private var COLOR_RED = Color.parseColor("#FF3B30")
    private lateinit var segControl: LiquidSegmentedControl

    private companion object {
        const val REQ_PICK_FILES = 3001
        const val GITHUB_RELEASES_API = "https://api.github.com/repos/luojiayiainioooo/ClipBridge/releases/latest"
        const val GITHUB_RELEASES_WEB = "https://github.com/luojiayiainioooo/ClipBridge/releases"
    }

    private fun applyPalette() {
        val sysDark = (resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK) == Configuration.UI_MODE_NIGHT_YES
        isDarkMode = when (prefs.themeMode) {
            "dark" -> true
            "light" -> false
            else -> sysDark
        }
        if (isDarkMode) {
            COLOR_BG = Color.parseColor("#0A0C12")
            COLOR_SURFACE = Color.argb(150, 34, 38, 48)
            COLOR_GLASS_BORDER = Color.argb(54, 255, 255, 255)
            COLOR_FIELD = Color.argb(155, 42, 46, 56)
            COLOR_SEPARATOR = Color.argb(28, 255, 255, 255)
            COLOR_TEXT_PRIMARY = Color.parseColor("#F5F5F7")
            COLOR_TEXT_SECONDARY = Color.argb(165, 235, 235, 245)
            COLOR_BLUE = Color.parseColor("#0A84FF")
            COLOR_CYAN = Color.parseColor("#38BDF8")
            COLOR_INDIGO = Color.parseColor("#7D7AFF")
            COLOR_GREEN = Color.parseColor("#30D158")
            COLOR_ORANGE = Color.parseColor("#FF9F0A")
            COLOR_RED = Color.parseColor("#FF453A")
        } else {
            COLOR_BG = Color.parseColor("#EEF2FA")
            COLOR_SURFACE = Color.argb(185, 255, 255, 255)
            COLOR_GLASS_BORDER = Color.argb(220, 255, 255, 255)
            COLOR_FIELD = Color.argb(155, 255, 255, 255)
            COLOR_SEPARATOR = Color.argb(30, 60, 60, 67)
            COLOR_TEXT_PRIMARY = Color.parseColor("#111114")
            COLOR_TEXT_SECONDARY = Color.argb(155, 28, 28, 34)
            COLOR_BLUE = Color.parseColor("#007AFF")
            COLOR_CYAN = Color.parseColor("#0284C7")
            COLOR_INDIGO = Color.parseColor("#5856D6")
            COLOR_GREEN = Color.parseColor("#1FAF4B")
            COLOR_ORANGE = Color.parseColor("#F59E0B")
            COLOR_RED = Color.parseColor("#FF3B30")
        }
    }

    private fun toggleThemeMode() {
        prefs.themeMode = if (isDarkMode) "light" else "dark"
        applyPalette()
        applyStatusBarTheme()
        setContentView(buildRootView())
        updateStatusUi(SyncForegroundService.status.value)
        renderHistory(HistoryStore.items.value)
        val count = HistoryStore.totalCount.value
        tvHistoryHeader.text = if (count > 0) "历史记录 · $count" else "历史记录"
    }

    private fun applyStatusBarTheme() {
        window.statusBarColor = COLOR_BG
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
            @Suppress("DEPRECATION")
            window.decorView.systemUiVisibility = if (isDarkMode) 0 else View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR
        }
    }

    private lateinit var prefs: AppPrefs
    private lateinit var writer: ClipboardWriter

    private lateinit var statusCardView: LinearLayout
    private lateinit var dotView: View
    private lateinit var statusTitle: TextView
    private lateinit var statusBadge: TextView
    private lateinit var statusSub: TextView
    private lateinit var btnSettingsToggle: TextView
    private lateinit var btnPause: TextView
    private lateinit var btnPrivGrant: TextView
    private var btnLiveIslandGrant: TextView? = null
    private lateinit var settingsDrawer: LinearLayout
    private lateinit var etIp: EditText
    private lateinit var etPort: EditText
    private lateinit var etCode: EditText
    private lateinit var tvDiscoverInfo: TextView
    private lateinit var tvHistoryHeader: TextView
    private lateinit var etSearch: EditText
    private lateinit var historyContainer: LinearLayout

    private var discoveredCertFp: String = ""
    private var settingsExpanded: Boolean = false

    private val shizukuPermListener = Shizuku.OnRequestPermissionResultListener { _, grantResult ->
        if (grantResult == PackageManager.PERMISSION_GRANTED) {
            toast("已授权 Shizuku 后台监听")
            startSyncService(SyncForegroundService.ACTION_START)
        } else {
            toast("未获得 Shizuku 权限")
        }
        refreshPrivUi()
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        HistoryStore.init(this, loadList = false)
        prefs = AppPrefs(this)
        writer = ClipboardWriter(this)
        settingsExpanded = !prefs.isPaired
        Shizuku.addRequestPermissionResultListener(shizukuPermListener)

        applyPalette()
        applyStatusBarTheme()

        setContentView(buildRootView())
        requestNotificationPermissionIfNeeded()

        if (prefs.isPaired) {
            startSyncService(SyncForegroundService.ACTION_START)
        }

        uiScope.launch {
            SyncForegroundService.status.collectLatest { st ->
                updateStatusUi(st)
            }
        }
        uiScope.launch {
            HistoryStore.items.collectLatest { list ->
                renderHistory(list)
            }
        }
        uiScope.launch {
            HistoryStore.totalCount.collectLatest { count ->
                tvHistoryHeader.text = if (count > 0) "历史记录 · $count" else "历史记录"
            }
        }
        refreshPrivUi()
    }

    override fun onStart() {
        super.onStart()
        if (!uiAttached) {
            uiAttached = true
            HistoryStore.attachUi(this)
        }
    }

    override fun onResume() {
        super.onResume()
        keepAliveForExternalFlow = false
        refreshLiveIslandUi()
    }

    override fun onStop() {
        super.onStop()
        if (uiAttached) {
            uiAttached = false
            HistoryStore.detachUi()
        }
        thumbCache.evictAll()
        // 主界面已启用多任务隐身，配对后切回桌面时直接销毁 Activity 壳，
        // 彻底释放 HWUI / GPU 图形缓冲区与 View 树（约 30-40 MB），后台同步服务不受影响。
        if (!isChangingConfigurations && !keepAliveForExternalFlow && !isFinishing && prefs.isPaired) {
            finish()
        }
    }

    override fun onTrimMemory(level: Int) {
        super.onTrimMemory(level)
        if (level >= ComponentCallbacks2.TRIM_MEMORY_UI_HIDDEN) {
            thumbCache.evictAll()
            HistoryStore.releaseUiCache()
        }
    }

    override fun onDestroy() {
        super.onDestroy()
        if (uiAttached) {
            uiAttached = false
            HistoryStore.detachUi()
        }
        thumbCache.evictAll()
        uiScope.cancel()
        Shizuku.removeRequestPermissionResultListener(shizukuPermListener)
    }

    private fun buildRootView(): View {
        val scroll = ScrollView(this).apply {
            background = makeAmbientBackground()
            isVerticalScrollBarEnabled = false
            clipToPadding = false
        }
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(16), dp(20), dp(16), dp(36))
        }
        ViewCompat.setOnApplyWindowInsetsListener(scroll) { _, insets ->
            val safe = insets.getInsets(
                WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout()
            )
            root.setPadding(
                dp(16) + safe.left,
                safe.top + dp(12),
                dp(16) + safe.right,
                safe.bottom + dp(32)
            )
            insets
        }
        scroll.addView(root)

        // Top Navigation Bar (ClipBridge 专属矢量玻璃标识 + 大标题 + 右侧操作)
        val navRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(dp(2), dp(4), dp(2), dp(16))
        }
        navRow.addView(
            BrandLogoView(this, isDarkMode),
            LinearLayout.LayoutParams(dp(38), dp(38)).apply { marginEnd = dp(11) }
        )
        val brandCol = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            layoutParams = LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f)
        }
        brandCol.addView(TextView(this).apply {
            text = "ClipBridge"
            textSize = 24f
            letterSpacing = -0.025f
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_TEXT_PRIMARY)
            includeFontPadding = false
        })
        brandCol.addView(TextView(this).apply {
            text = "LAN SYNC · E2EE"
            textSize = 10.5f
            letterSpacing = 0.08f
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_CYAN)
            setPadding(0, dp(2), 0, 0)
        })
        navRow.addView(brandCol)
        val btnThemeToggle = TextView(this).apply {
            text = if (isDarkMode) "日间" else "夜间"
            textSize = 13f
            gravity = Gravity.CENTER
            minWidth = dp(52)
            minHeight = dp(36)
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_TEXT_PRIMARY)
            setPadding(dp(12), dp(6), dp(12), dp(6))
            background = makeGlassDrawable(dp(999))
            applyPressFeedback(this)
            setOnClickListener { toggleThemeMode() }
        }
        navRow.addView(
            btnThemeToggle,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                marginEnd = dp(8)
            }
        )
        btnSettingsToggle = TextView(this).apply {
            text = if (settingsExpanded) "完成" else "设置"
            textSize = 13f
            gravity = Gravity.CENTER
            minWidth = dp(52)
            minHeight = dp(36)
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_BLUE)
            setPadding(dp(12), dp(6), dp(12), dp(6))
            background = makeGlassDrawable(dp(999))
            applyPressFeedback(this)
            setOnClickListener {
                settingsExpanded = !settingsExpanded
                settingsDrawer.visibility = if (settingsExpanded) View.VISIBLE else View.GONE
                text = if (settingsExpanded) "完成" else "设置"
            }
        }
        navRow.addView(btnSettingsToggle)
        root.addView(navRow)

        // Status Grouped Surface (支持动态语义色边缘微光与状态胶囊)
        statusCardView = makeGroupedSurface()
        val statusCard = statusCardView
        val topRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        dotView = View(this).apply {
            layoutParams = LinearLayout.LayoutParams(dp(11), dp(11)).apply { marginEnd = dp(10) }
            background = statusDotDrawable(COLOR_TEXT_SECONDARY)
        }
        statusTitle = TextView(this).apply {
            text = if (prefs.isPaired) "等待连入 WiFi" else "尚未配对电脑"
            textSize = 17f
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_TEXT_PRIMARY)
            layoutParams = LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f)
        }
        statusBadge = TextView(this).apply {
            text = if (prefs.isPaired) "待连接" else "未配对"
            textSize = 11f
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_BLUE)
            setPadding(dp(9), dp(4), dp(9), dp(4))
            background = makeTintedChipDrawable(COLOR_BLUE)
        }
        topRow.addView(dotView)
        topRow.addView(statusTitle)
        topRow.addView(statusBadge)
        statusCard.addView(topRow)

        statusSub = TextView(this).apply {
            text = if (prefs.isPaired) "${prefs.pcName} · ${prefs.lastPcIp}:${prefs.lastPcPort}" else "轻点右上角设置完成局域网配对"
            textSize = 12f
            setTextColor(COLOR_TEXT_SECONDARY)
            setPadding(dp(21), dp(4), 0, dp(14))
        }
        statusCard.addView(statusSub)

        // Compact iOS Pill Action Bar（主操作双色锚点：发剪贴板=蓝紫液态渐变，发文件=翡翠青玻璃着色）
        val actionRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        btnPause = makePillButton("暂停", filled = false) {
            startSyncService(SyncForegroundService.ACTION_TOGGLE_PAUSE)
        }
        val btnReconnect = makePillButton("重连", filled = false) {
            startSyncService(SyncForegroundService.ACTION_RECONNECT)
        }
        val btnSend = makePillButton("发剪贴板", filled = true) {
            startSyncService(SyncForegroundService.ACTION_MANUAL_SEND)
        }
        val btnSendFile = makeTintedPillButton("发文件", COLOR_GREEN) {
            pickFilesToSend()
        }
        actionRow.addView(btnPause, weightedParams())
        actionRow.addView(btnReconnect, weightedParams(dp(6)))
        actionRow.addView(btnSend, weightedParams(dp(6)))
        actionRow.addView(btnSendFile, weightedParams(dp(6)))
        statusCard.addView(actionRow)

        btnPrivGrant = makePillButton("授权后台无感监听 (Root / Shizuku)", filled = false) {
            requestRootOrShizukuPermission()
        }.apply {
            visibility = View.GONE
        }
        statusCard.addView(
            btnPrivGrant,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = dp(10)
            }
        )
        root.addView(statusCard, groupParams())

        // Collapsible Settings Drawer (Pairing + Keep-Alive, hidden by default once paired)
        settingsDrawer = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            visibility = if (settingsExpanded) View.VISIBLE else View.GONE
        }

        // Pairing Group
        settingsDrawer.addView(makeSectionLabel("设备配对"))
        val pairCard = makeGroupedSurface()
        tvDiscoverInfo = TextView(this).apply {
            text = "在电脑托盘开启配对模式后，轻点下方搜索"
            textSize = 12f
            setTextColor(COLOR_TEXT_SECONDARY)
            setPadding(0, 0, 0, dp(10))
        }
        pairCard.addView(tvDiscoverInfo)

        pairCard.addView(makePillButton("搜索局域网电脑", filled = true) {
            discoverPairingPc()
        })

        etIp = makeInputField("电脑局域网 IP", prefs.lastPcIp)
        etPort = makeInputField("端口", prefs.lastPcPort.toString())
        etCode = makeInputField("6 位配对码", "")
        pairCard.addView(etIp, fieldParams())
        pairCard.addView(etPort, fieldParams())
        pairCard.addView(etCode, fieldParams())

        val pairBtnRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        pairBtnRow.addView(makePillButton("配对并连接", filled = true) { performPairing() }, weightedParams())
        pairBtnRow.addView(
            makePillButton("解除配对", filled = false, textColor = COLOR_RED) {
                prefs.clearPairing()
                HistoryStore.clear()
                runCatching { File(cacheDir, "clip_images").deleteRecursively() }
                startSyncService(SyncForegroundService.ACTION_STOP)
                toast("已解除配对")
            },
            weightedParams(dp(8))
        )
        pairCard.addView(pairBtnRow, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = dp(12) })
        settingsDrawer.addView(pairCard, groupParams())

        // Keep-Alive Group
        settingsDrawer.addView(makeSectionLabel("后台权限"))
        val keepCard = makeGroupedSurface()
        val keepRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        keepRow.addView(makePillButton("电池无限制", filled = false) { openBatteryUnrestricted() }, weightedParams())
        keepRow.addView(makePillButton("允许自启动", filled = false) { openXiaomiAutoStart() }, weightedParams(dp(8)))
        keepCard.addView(keepRow)
        btnLiveIslandGrant = makePillButton("开启实况灵动岛进度", filled = false) {
            keepAliveForExternalFlow = true
            TransferIslandNotifier.openLiveUpdateSettings(this)
        }.apply {
            visibility = if (Build.VERSION.SDK_INT >= 36 && !TransferIslandNotifier.canPostLiveUpdates(this@MainActivity)) {
                View.VISIBLE
            } else {
                View.GONE
            }
        }
        keepCard.addView(
            btnLiveIslandGrant,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                topMargin = dp(8)
            }
        )
        settingsDrawer.addView(keepCard, groupParams())

        // About & Update Group
        settingsDrawer.addView(makeSectionLabel("关于与安全"))
        val aboutCard = makeGroupedSurface()
        aboutCard.addView(TextView(this).apply {
            text = "ClipBridge v${BuildConfig.VERSION_NAME} · 已自动跳过密码管理器敏感内容"
            textSize = 12f
            setTextColor(COLOR_TEXT_SECONDARY)
            setPadding(0, 0, 0, dp(10))
        })
        aboutCard.addView(makePillButton("检查 GitHub 更新", filled = false) { checkGithubUpdate() })
        settingsDrawer.addView(aboutCard, groupParams())

        root.addView(settingsDrawer)

        // History Section (Primary Focus)
        val histHeaderRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(dp(14), dp(2), dp(10), dp(6))
        }
        tvHistoryHeader = TextView(this).apply {
            text = "历史记录"
            textSize = 12f
            setTextColor(COLOR_TEXT_SECONDARY)
        }
        val btnClearHist = TextView(this).apply {
            text = "清空"
            textSize = 12f
            setTextColor(COLOR_RED)
            setPadding(dp(10), dp(4), dp(6), dp(4))
            setOnClickListener {
                AlertDialog.Builder(this@MainActivity)
                    .setTitle("清空剪贴板历史")
                    .setMessage("将清空本机所有历史记录（含已置顶条目），是否继续？")
                    .setPositiveButton("清空") { _, _ ->
                        HistoryStore.clear()
                        toast("已清空历史记录")
                    }
                    .setNegativeButton("取消", null)
                    .show()
            }
        }
        histHeaderRow.addView(tvHistoryHeader, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        histHeaderRow.addView(btnClearHist)
        root.addView(histHeaderRow)

        etSearch = EditText(this).apply {
            hint = "搜索剪贴板历史"
            textSize = 14f
            setTextColor(COLOR_TEXT_PRIMARY)
            setHintTextColor(COLOR_TEXT_SECONDARY)
            setSingleLine(true)
            setPadding(dp(16), dp(10), dp(16), dp(10))
            background = makeGlassFieldDrawable(dp(999))
            addTextChangedListener(object : TextWatcher {
                override fun beforeTextChanged(s: CharSequence?, start: Int, count: Int, after: Int) {}
                override fun onTextChanged(s: CharSequence?, start: Int, before: Int, count: Int) {
                    HistoryStore.setSearchQuery(s?.toString().orEmpty())
                }
                override fun afterTextChanged(s: Editable?) {}
            })
        }
        root.addView(
            etSearch,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                bottomMargin = dp(10)
            }
        )

        segControl = LiquidSegmentedControl(
            context = this,
            labels = listOf("全部", "文字", "图片"),
            keys = listOf("all", "text", "image")
        ) { type ->
            currentFilterType = type
            HistoryStore.setFilterType(type)
        }.apply {
            setDarkMode(isDarkMode)
            setSelectedKey(currentFilterType, animate = false)
        }
        root.addView(
            segControl,
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, dp(38)).apply {
                bottomMargin = dp(12)
            }
        )

        val histCard = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            background = makeGlassDrawable(dp(16))
        }
        historyContainer = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        histCard.addView(historyContainer)
        root.addView(histCard, groupParams())

        return scroll
    }

    private fun updateStatusUi(st: ServiceStatus) {
        val accentColor = when {
            !prefs.isPaired -> COLOR_BLUE
            st.authRejected -> COLOR_RED
            st.sleeping || !st.wifiAvailable -> COLOR_ORANGE
            st.paused -> COLOR_ORANGE
            st.state == SyncWebSocketClient.State.CONNECTED -> COLOR_GREEN
            st.state == SyncWebSocketClient.State.CONNECTING -> COLOR_CYAN
            else -> COLOR_TEXT_SECONDARY
        }
        dotView.background = statusDotDrawable(accentColor)
        statusCardView.background = makeStatusSurfaceDrawable(accentColor, st.state == SyncWebSocketClient.State.CONNECTED)
        statusBadge.text = when {
            !prefs.isPaired -> "待配对"
            st.authRejected -> "需重配"
            st.sleeping || !st.wifiAvailable -> "省电休眠"
            st.paused -> "已暂停"
            st.state == SyncWebSocketClient.State.CONNECTED -> "实时在线"
            st.state == SyncWebSocketClient.State.CONNECTING -> "连接中"
            else -> "等待电脑"
        }
        statusBadge.setTextColor(accentColor)
        statusBadge.background = makeTintedChipDrawable(accentColor)
        statusTitle.text = when {
            !prefs.isPaired -> "尚未配对电脑"
            st.sleeping || !st.wifiAvailable -> "已休眠 · 离家省电中"
            st.paused -> "同步已暂停"
            st.state == SyncWebSocketClient.State.CONNECTED -> "已连接 · ${st.pcName.ifEmpty { "Windows" }}"
            st.state == SyncWebSocketClient.State.CONNECTING -> "正在连接电脑"
            st.authRejected -> "配对已失效"
            else -> "已连 WiFi · 未找到电脑"
        }
        statusSub.text = when {
            !prefs.isPaired -> "轻点右上角设置完成局域网配对"
            st.sleeping || !st.wifiAvailable -> "当前未连接 WiFi，回到家连入 WiFi 后自动唤醒"
            st.authRejected -> "电脑端已撤销或重置配对，请点右上角设置重新配对"
            st.state != SyncWebSocketClient.State.CONNECTED && st.pcIp.isNotEmpty() -> {
                val priv = if (st.shizukuActive) "后台监听就绪" else "未授权后台监听"
                "请确认电脑已启动 ClipBridge · $priv"
            }
            st.pcIp.isNotEmpty() -> {
                val priv = if (st.shizukuActive) "后台监听就绪" else "未授权后台监听"
                "${st.pcIp} · $priv"
            }
            else -> "请保持与电脑在同一局域网"
        }
        btnPause.text = if (st.paused) "恢复" else "暂停"
        refreshPrivUi()
    }

    private fun refreshPrivUi() {
        val st = SyncForegroundService.status.value
        if (st.sleeping) {
            btnPrivGrant.visibility = View.GONE
            return
        }
        val binderAlive = try { Shizuku.pingBinder() } catch (_: Throwable) { false }
        val granted = st.shizukuActive || (binderAlive && try {
            Shizuku.checkSelfPermission() == PackageManager.PERMISSION_GRANTED
        } catch (_: Throwable) { false })
        btnPrivGrant.visibility = if (granted) View.GONE else View.VISIBLE
    }

    private fun requestRootOrShizukuPermission() {
        uiScope.launch {
            val rootOk = withContext(Dispatchers.IO) {
                runCatching {
                    val p = ProcessBuilder("su", "-c", "id").redirectErrorStream(true).start()
                    val out = p.inputStream.bufferedReader().readText()
                    p.waitFor()
                    out.contains("uid=0")
                }.getOrDefault(false)
            }
            if (rootOk) {
                toast("Root 授权成功")
                startSyncService(SyncForegroundService.ACTION_START)
                refreshPrivUi()
                return@launch
            }
            val alive = try { Shizuku.pingBinder() } catch (_: Throwable) { false }
            if (!alive) {
                toast("请在 Root 管理器中授权或启动 Shizuku")
                return@launch
            }
            if (Shizuku.checkSelfPermission() == PackageManager.PERMISSION_GRANTED) {
                refreshPrivUi()
                return@launch
            }
            keepAliveForExternalFlow = true
            Shizuku.requestPermission(1001)
        }
    }

    private fun discoverPairingPc() {
        tvDiscoverInfo.text = "正在扫描局域网电脑…"
        uiScope.launch {
            val hash16 = CryptoUtil.deviceIdHash16(prefs.deviceId)
            val found = withContext(Dispatchers.IO) {
                LanDiscoverer(this@MainActivity).discover(hash16, 2500L)
            }
            if (found != null) {
                etIp.setText(found.ip)
                etPort.setText(found.port.toString())
                discoveredCertFp = found.certFp
                val fpPreview = found.certFp.take(16).uppercase().chunked(4).joinToString("-")
                tvDiscoverInfo.text = "已发现 ${found.pcName.ifEmpty { found.ip }} · 指纹 $fpPreview"
            } else {
                tvDiscoverInfo.text = "未发现电脑，请确认电脑端已开启配对模式"
            }
        }
    }

    private fun performPairing() {
        val ip = etIp.text.toString().trim()
        val port = etPort.text.toString().trim().toIntOrNull() ?: 28474
        val code = etCode.text.toString().trim()
        if (ip.isEmpty() || code.length != 6) {
            toast("请先搜索电脑并输入 6 位配对码")
            return
        }
        if (discoveredCertFp.isEmpty()) {
            toast("请先点击搜索局域网电脑")
            return
        }
        val fpPreview = discoveredCertFp.take(16).uppercase().chunked(4).joinToString("-")
        AlertDialog.Builder(this)
            .setTitle("核对电脑安全指纹")
            .setMessage("即将与 $ip:$port 建立加密绑定。\n\n安全指纹：\n$fpPreview\n\n请确认与电脑配对页显示的指纹一致。")
            .setPositiveButton("指纹一致，配对") { _, _ ->
                executePairing(ip, port, code)
            }
            .setNegativeButton("取消", null)
            .show()
    }

    private fun executePairing(ip: String, port: Int, code: String) {
        uiScope.launch {
            val res = withContext(Dispatchers.IO) {
                pairWithPC(
                    ip = ip,
                    port = port,
                    certFp = discoveredCertFp,
                    pairToken = "",
                    pairCode = code,
                    deviceId = prefs.deviceId,
                    deviceName = prefs.deviceName
                )
            }
            res.onSuccess { pr ->
                prefs.sharedKey = pr.sharedKey
                prefs.pcCertFp = pr.certFp
                prefs.pcName = pr.pcName
                prefs.lastPcIp = ip
                prefs.lastPcPort = port
                settingsExpanded = false
                settingsDrawer.visibility = View.GONE
                btnSettingsToggle.text = "设置"
                toast("配对成功")
                startSyncService(SyncForegroundService.ACTION_START)
            }.onFailure { e ->
                toast("配对失败: ${e.message}")
            }
        }
    }

    private fun renderHistory(items: List<HistoryItem>) {
        historyContainer.removeAllViews()
        if (items.isEmpty()) {
            historyContainer.addView(TextView(this).apply {
                text = if (etSearch.text.isNullOrBlank()) "暂无剪贴板记录" else "未找到匹配内容"
                textSize = 15f
                setTextColor(COLOR_TEXT_SECONDARY)
                gravity = Gravity.CENTER
                setPadding(dp(16), dp(28), dp(16), dp(28))
            })
            return
        }
        val fmt = SimpleDateFormat("MM-dd HH:mm", Locale.getDefault())
        items.forEachIndexed { idx, item ->
            if (idx > 0) {
                historyContainer.addView(View(this).apply {
                    setBackgroundColor(COLOR_SEPARATOR)
                    layoutParams = LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 1).apply {
                        marginStart = dp(16)
                    }
                })
            }
            val row = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                setPadding(dp(16), dp(13), dp(16), dp(13))
                applyPressFeedback(this)
                setOnClickListener {
                    EchoGuard.markApplied(item.hash)
                    if (item.type == "text" && item.text != null) {
                        writer.writeText(item.text)
                        toast("已复制")
                    } else if (item.type == "image" && item.imagePath != null) {
                        val f = File(item.imagePath)
                        if (f.exists()) {
                            writer.writeImagePng(f.readBytes())
                            toast("已复制图片")
                        }
                    }
                }
            }
            if (item.type == "image" && item.imagePath != null) {
                val imgPath = item.imagePath
                val iv = ImageView(this).apply {
                    adjustViewBounds = true
                    maxHeight = dp(120)
                    tag = imgPath
                }
                row.addView(iv)
                val cached = thumbCache.get(imgPath)
                if (cached != null && !cached.isRecycled) {
                    iv.setImageBitmap(cached)
                } else {
                    // 后台 IO 线程异步解码 RGB_565 缩略图，内存减半且不阻塞 UI 主线程。
                    uiScope.launch {
                        val decoded = withContext(Dispatchers.IO) {
                            runCatching {
                                val f = File(imgPath)
                                if (!f.exists()) return@runCatching null
                                val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
                                BitmapFactory.decodeFile(imgPath, bounds)
                                if (bounds.outWidth <= 0 || bounds.outHeight <= 0) return@runCatching null
                                var sample = 1
                                while (bounds.outWidth / sample > 480 || bounds.outHeight / sample > 480) {
                                    sample *= 2
                                }
                                BitmapFactory.decodeFile(
                                    imgPath,
                                    BitmapFactory.Options().apply {
                                        inSampleSize = sample
                                        inPreferredConfig = Bitmap.Config.RGB_565
                                    }
                                )
                            }.getOrNull()
                        }
                        if (decoded != null) {
                            thumbCache.put(imgPath, decoded)
                            if (iv.tag == imgPath && iv.isAttachedToWindow) {
                                iv.setImageBitmap(decoded)
                            }
                        }
                    }
                }
            } else {
                row.addView(TextView(this).apply {
                    text = item.text.orEmpty()
                    maxLines = 3
                    ellipsize = TextUtils.TruncateAt.END
                    textSize = 15f
                    setLineSpacing(dp(2).toFloat(), 1f)
                    setTextColor(COLOR_TEXT_PRIMARY)
                })
            }
            val metaRow = LinearLayout(this).apply {
                orientation = LinearLayout.HORIZONTAL
                gravity = Gravity.CENTER_VERTICAL
                setPadding(0, dp(6), 0, 0)
            }
            if (item.pinned) {
                metaRow.addView(
                    makeMicroTag("置顶", COLOR_ORANGE),
                    LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                        marginEnd = dp(6)
                    }
                )
            }
            val typeLabel = if (item.type == "image") "图片" else "文字"
            val typeColor = if (item.type == "image") COLOR_INDIGO else COLOR_BLUE
            metaRow.addView(
                makeMicroTag(typeLabel, typeColor),
                LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                    marginEnd = dp(8)
                }
            )
            metaRow.addView(TextView(this).apply {
                text = "${fmt.format(Date(item.timestamp * 1000))} · ${item.origin.ifEmpty { "本机" }}"
                textSize = 12f
                setTextColor(COLOR_TEXT_SECONDARY)
            })
            row.addView(metaRow)
            row.setOnLongClickListener {
                val pinAction = if (item.pinned) "取消置顶" else "置顶此条"
                AlertDialog.Builder(this)
                    .setItems(arrayOf(pinAction, "删除此条")) { _, which ->
                        when (which) {
                            0 -> {
                                HistoryStore.togglePin(item.id)
                                toast(if (item.pinned) "已取消置顶" else "已置顶")
                            }
                            1 -> {
                                HistoryStore.remove(item.id)
                                toast("已删除")
                            }
                        }
                    }
                    .show()
                true
            }
            historyContainer.addView(row)
        }
    }

    private fun pickFilesToSend() {
        if (!prefs.isPaired) {
            toast("请先完成电脑配对")
            return
        }
        val intent = Intent(Intent.ACTION_OPEN_DOCUMENT).apply {
            addCategory(Intent.CATEGORY_OPENABLE)
            type = "*/*"
            putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
        }
        runCatching {
            keepAliveForExternalFlow = true
            @Suppress("DEPRECATION")
            startActivityForResult(intent, REQ_PICK_FILES)
        }.onFailure {
            keepAliveForExternalFlow = false
            toast("无法打开系统文件选择器")
        }
    }

    @Suppress("DEPRECATION")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode != REQ_PICK_FILES || resultCode != RESULT_OK || data == null) return
        val uris = ArrayList<Uri>()
        data.clipData?.let { cd ->
            for (i in 0 until cd.itemCount) {
                cd.getItemAt(i)?.uri?.let { uris.add(it) }
            }
        } ?: data.data?.let { uris.add(it) }
        if (uris.isEmpty()) return

        val batch = ArrayList<PendingUpload>()
        for (uri in uris.take(20)) {
            FileUploader.prepareUpload(this, uri)?.let { batch.add(it) }
        }
        if (batch.isEmpty()) {
            toast("无法读取所选文件")
            return
        }
        if (SyncForegroundService.enqueueUploads(batch)) {
            startSyncService(SyncForegroundService.ACTION_UPLOAD_FILES)
            toast("正在发送 ${batch.size} 个文件到电脑…")
        } else {
            toast("发送队列已满，请稍后再试")
        }
    }

    private fun checkGithubUpdate() {
        toast("正在检查更新…")
        uiScope.launch {
            val res = withContext(Dispatchers.IO) {
                runCatching {
                    val conn = (URL(GITHUB_RELEASES_API).openConnection() as HttpURLConnection).apply {
                        connectTimeout = 5000
                        readTimeout = 5000
                        requestMethod = "GET"
                        setRequestProperty("Accept", "application/vnd.github+json")
                        setRequestProperty("User-Agent", "ClipBridge/${BuildConfig.VERSION_NAME}")
                    }
                    try {
                        if (conn.responseCode != 200) return@runCatching null
                        val body = conn.inputStream.bufferedReader().readText()
                        val obj = JSONObject(body)
                        Pair(obj.optString("tag_name"), obj.optString("html_url", GITHUB_RELEASES_WEB))
                    } finally {
                        conn.disconnect()
                    }
                }.getOrNull()
            }
            if (res == null || res.first.isEmpty()) {
                toast("检查更新失败，请确认网络可访问 GitHub")
                return@launch
            }
            val latest = res.first.removePrefix("v")
            val current = BuildConfig.VERSION_NAME.removePrefix("v")
            if (latest == current) {
                toast("当前已是最新版本 v$current")
            } else {
                AlertDialog.Builder(this@MainActivity)
                    .setTitle("发现新版本 ${res.first}")
                    .setMessage("当前版本：v$current\n最新版本：${res.first}\n\n是否前往 GitHub 下载页面？")
                    .setPositiveButton("前往下载") { _, _ ->
                        runCatching {
                            startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(res.second)))
                        }
                    }
                    .setNegativeButton("稍后", null)
                    .show()
            }
        }
    }

    private fun startSyncService(action: String) {
        val intent = Intent(this, SyncForegroundService::class.java).apply { this.action = action }
        ContextCompat.startForegroundService(this, intent)
    }

    private fun requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= 33 &&
            ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            keepAliveForExternalFlow = true
            ActivityCompat.requestPermissions(this, arrayOf(Manifest.permission.POST_NOTIFICATIONS), 2001)
        }
    }

    private fun openBatteryUnrestricted() {
        keepAliveForExternalFlow = true
        try {
            val pm = getSystemService(POWER_SERVICE) as PowerManager
            if (!pm.isIgnoringBatteryOptimizations(packageName)) {
                startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:$packageName")))
                return
            }
        } catch (_: Throwable) {}
        openAppDetails()
    }

    private fun openXiaomiAutoStart() {
        keepAliveForExternalFlow = true
        try {
            val intent = Intent().apply {
                component = ComponentName("com.miui.securitycenter", "com.miui.permcenter.autostart.AutoStartManagementActivity")
            }
            startActivity(intent)
        } catch (_: Throwable) {
            openAppDetails()
        }
    }

    private fun refreshLiveIslandUi() {
        val btn = btnLiveIslandGrant ?: return
        btn.visibility = if (Build.VERSION.SDK_INT >= 36 && !TransferIslandNotifier.canPostLiveUpdates(this)) {
            View.VISIBLE
        } else {
            View.GONE
        }
    }

    private fun openAppDetails() {
        keepAliveForExternalFlow = true
        startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName")))
    }

    private fun makeGroupedSurface(): LinearLayout = LinearLayout(this).apply {
        orientation = LinearLayout.VERTICAL
        background = makeGlassDrawable(dp(16))
        setPadding(dp(16), dp(14), dp(16), dp(14))
    }

    private fun makeSectionLabel(label: String): TextView = TextView(this).apply {
        text = label
        textSize = 12f
        setTextColor(COLOR_TEXT_SECONDARY)
        setPadding(dp(14), dp(2), dp(14), dp(6))
    }

    private fun makePillButton(
        label: String,
        filled: Boolean,
        textColor: Int = if (filled) Color.WHITE else COLOR_BLUE,
        onClick: () -> Unit
    ): TextView = TextView(this).apply {
        text = label
        textSize = 13f
        gravity = Gravity.CENTER
        setTypeface(Typeface.DEFAULT_BOLD)
        setTextColor(textColor)
        setPadding(dp(10), dp(9), dp(10), dp(9))
        background = if (filled) makePrimaryGlassButton() else makeGlassDrawable(dp(999))
        applyPressFeedback(this)
        setOnClickListener { onClick() }
    }

    private fun makeInputField(hintText: String, initial: String): EditText = EditText(this).apply {
        hint = hintText
        setText(initial)
        textSize = 14f
        setTextColor(COLOR_TEXT_PRIMARY)
        setHintTextColor(COLOR_TEXT_SECONDARY)
        setSingleLine(true)
        setPadding(dp(14), dp(10), dp(14), dp(10))
        background = makeGlassFieldDrawable(dp(12))
    }

    private fun makeTintedPillButton(
        label: String,
        tintColor: Int,
        onClick: () -> Unit
    ): TextView = TextView(this).apply {
        text = label
        textSize = 13f
        gravity = Gravity.CENTER
        setTypeface(Typeface.DEFAULT_BOLD)
        setTextColor(tintColor)
        setPadding(dp(10), dp(9), dp(10), dp(9))
        background = makeTintedChipDrawable(tintColor, radiusPx = dp(999), fillAlpha = if (isDarkMode) 44 else 30, strokeAlpha = if (isDarkMode) 115 else 90)
        applyPressFeedback(this)
        setOnClickListener { onClick() }
    }

    private fun makeMicroTag(label: String, tintColor: Int): TextView = TextView(this).apply {
        text = label
        textSize = 10.5f
        setTypeface(Typeface.DEFAULT_BOLD)
        setTextColor(tintColor)
        setPadding(dp(6), dp(2), dp(6), dp(2))
        background = makeTintedChipDrawable(tintColor, radiusPx = dp(6), fillAlpha = if (isDarkMode) 42 else 26, strokeAlpha = if (isDarkMode) 75 else 55)
    }

    private fun makeTintedChipDrawable(
        tintColor: Int,
        radiusPx: Int = dp(999),
        fillAlpha: Int = if (isDarkMode) 40 else 26,
        strokeAlpha: Int = if (isDarkMode) 96 else 72
    ): GradientDrawable = GradientDrawable().apply {
        shape = GradientDrawable.RECTANGLE
        setColor(Color.argb(fillAlpha, Color.red(tintColor), Color.green(tintColor), Color.blue(tintColor)))
        setStroke(maxOf(1, dp(1)), Color.argb(strokeAlpha, Color.red(tintColor), Color.green(tintColor), Color.blue(tintColor)))
        cornerRadius = radiusPx.toFloat()
    }

    private fun makeStatusSurfaceDrawable(accentColor: Int, highlight: Boolean): GradientDrawable {
        val topTint = Color.argb(
            if (highlight) (if (isDarkMode) 36 else 22) else (if (isDarkMode) 18 else 10),
            Color.red(accentColor),
            Color.green(accentColor),
            Color.blue(accentColor)
        )
        val blendedTop = compositeOver(topTint, COLOR_SURFACE)
        return GradientDrawable(
            GradientDrawable.Orientation.TL_BR,
            intArrayOf(blendedTop, COLOR_SURFACE)
        ).apply {
            shape = GradientDrawable.RECTANGLE
            val border = if (highlight) {
                Color.argb(if (isDarkMode) 115 else 120, Color.red(accentColor), Color.green(accentColor), Color.blue(accentColor))
            } else {
                COLOR_GLASS_BORDER
            }
            setStroke(maxOf(1, dp(1)), border)
            cornerRadius = dp(16).toFloat()
        }
    }

    private fun compositeOver(fg: Int, bg: Int): Int {
        val a = Color.alpha(fg) / 255f
        val inv = 1f - a
        val r = (Color.red(fg) * a + Color.red(bg) * inv).toInt().coerceIn(0, 255)
        val g = (Color.green(fg) * a + Color.green(bg) * inv).toInt().coerceIn(0, 255)
        val b = (Color.blue(fg) * a + Color.blue(bg) * inv).toInt().coerceIn(0, 255)
        return Color.argb(Color.alpha(bg), r, g, b)
    }

    private fun statusDotDrawable(color: Int): GradientDrawable = GradientDrawable().apply {
        shape = GradientDrawable.OVAL
        setColor(color)
        setStroke(dp(2), Color.argb(if (isDarkMode) 95 else 75, Color.red(color), Color.green(color), Color.blue(color)))
    }

    private fun makeAmbientBackground(): Drawable = AmbientBackdropDrawable(isDarkMode)

    private fun makeGlassDrawable(radiusPx: Int): GradientDrawable = GradientDrawable().apply {
        shape = GradientDrawable.RECTANGLE
        setColor(COLOR_SURFACE)
        setStroke(maxOf(1, dp(1)), COLOR_GLASS_BORDER)
        cornerRadius = radiusPx.toFloat()
    }

    private fun makeGlassFieldDrawable(radiusPx: Int): GradientDrawable = GradientDrawable().apply {
        shape = GradientDrawable.RECTANGLE
        setColor(COLOR_FIELD)
        setStroke(maxOf(1, dp(1)), COLOR_GLASS_BORDER)
        cornerRadius = radiusPx.toFloat()
    }

    private fun makePrimaryGlassButton(): GradientDrawable = GradientDrawable(
        GradientDrawable.Orientation.TL_BR,
        if (isDarkMode) intArrayOf(
            Color.parseColor("#0A84FF"),
            Color.parseColor("#3B82F6"),
            Color.parseColor("#5E5CE6")
        ) else intArrayOf(
            Color.parseColor("#0A84FF"),
            Color.parseColor("#2563EB"),
            Color.parseColor("#5856D6")
        )
    ).apply {
        shape = GradientDrawable.RECTANGLE
        setStroke(maxOf(1, dp(1)), Color.argb(125, 255, 255, 255))
        cornerRadius = dp(999).toFloat()
    }

    @SuppressLint("ClickableViewAccessibility")
    private fun applyPressFeedback(v: View) {
        v.setOnTouchListener { view, event ->
            when (event.action) {
                MotionEvent.ACTION_DOWN -> {
                    view.animate().scaleX(0.97f).scaleY(0.97f).alpha(0.75f).setDuration(90).start()
                }
                MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                    view.animate().scaleX(1f).scaleY(1f).alpha(1f).setDuration(120).start()
                }
            }
            false
        }
    }

    private fun groupParams() = LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
        bottomMargin = dp(18)
    }

    private fun fieldParams() = LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
        topMargin = dp(8)
    }

    private fun weightedParams(marginStartPx: Int = 0) = LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply {
        marginStart = marginStartPx
    }

    private fun roundedRect(color: Int, radiusPx: Int) = GradientDrawable().apply {
        shape = GradientDrawable.RECTANGLE
        setColor(color)
        cornerRadius = radiusPx.toFloat()
    }

    private fun circleDrawable(color: Int) = GradientDrawable().apply {
        shape = GradientDrawable.OVAL
        setColor(color)
    }

    private fun dp(v: Int): Int = (v * resources.displayMetrics.density).toInt()
    private fun toast(msg: String) = Toast.makeText(this, msg, Toast.LENGTH_SHORT).show()
}

/**
 * 双主题液态玻璃氛围背景：在极简底色上叠两团克制的极光径向柔光（纯 Canvas 绘制，0 位图内存开销）。
 */
private class AmbientBackdropDrawable(private val darkMode: Boolean) : Drawable() {
    private val basePaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val orbLeftPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val orbRightPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private var lastW = 0
    private var lastH = 0

    override fun draw(canvas: Canvas) {
        val b = bounds
        val w = b.width()
        val h = b.height()
        if (w <= 0 || h <= 0) return
        if (w != lastW || h != lastH) {
            lastW = w
            lastH = h
            basePaint.shader = LinearGradient(
                0f, 0f, w.toFloat(), h.toFloat(),
                if (darkMode) intArrayOf(
                    Color.parseColor("#070B14"),
                    Color.parseColor("#0A0D16"),
                    Color.parseColor("#0D1020")
                ) else intArrayOf(
                    Color.parseColor("#E6F0FF"),
                    Color.parseColor("#F1F4FB"),
                    Color.parseColor("#EDEAF9")
                ),
                floatArrayOf(0f, 0.55f, 1f),
                Shader.TileMode.CLAMP
            )
            val r1 = w * 0.78f
            orbLeftPaint.shader = RadialGradient(
                w * 0.14f, w * 0.16f, r1,
                if (darkMode) Color.argb(66, 10, 132, 255) else Color.argb(56, 56, 189, 248),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
            val r2 = w * 0.72f
            orbRightPaint.shader = RadialGradient(
                w * 0.90f, w * 0.42f, r2,
                if (darkMode) Color.argb(46, 48, 209, 88) else Color.argb(44, 94, 92, 230),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        canvas.drawRect(b, basePaint)
        canvas.drawRect(b, orbLeftPaint)
        canvas.drawRect(b, orbRightPaint)
    }

    override fun setAlpha(alpha: Int) {}
    override fun setColorFilter(colorFilter: ColorFilter?) {}
    @Deprecated("Deprecated in Java")
    override fun getOpacity(): Int = PixelFormat.OPAQUE
}

/**
 * ClipBridge 专属液态玻璃矢量品牌标：
 * 蓝青紫极光圆角方标 + 顶部弧面高光 + 极简剪贴板卡扣与双向互传桥弧。
 */
private class BrandLogoView(
    context: android.content.Context,
    private val darkMode: Boolean
) : View(context) {
    private val rect = RectF()
    private val bgPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val glossPaint = Paint(Paint.ANTI_ALIAS_FLAG)
    private val rimPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        style = Paint.Style.STROKE
        strokeWidth = 1.1f * resources.displayMetrics.density
    }
    private val glyphPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = Color.WHITE
        style = Paint.Style.STROKE
        strokeCap = Paint.Cap.ROUND
        strokeJoin = Paint.Join.ROUND
    }
    private val dotPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
        color = Color.argb(235, 255, 255, 255)
        style = Paint.Style.FILL
    }
    private val glyphPath = Path()

    override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
        super.onSizeChanged(w, h, oldw, oldh)
        if (w <= 0 || h <= 0) return
        bgPaint.shader = LinearGradient(
            0f, 0f, w.toFloat(), h.toFloat(),
            intArrayOf(
                Color.parseColor("#0EA5E9"),
                Color.parseColor("#0A84FF"),
                Color.parseColor("#5E5CE6")
            ),
            floatArrayOf(0f, 0.52f, 1f),
            Shader.TileMode.CLAMP
        )
        glossPaint.shader = LinearGradient(
            0f, 0f, 0f, h * 0.55f,
            Color.argb(if (darkMode) 95 else 120, 255, 255, 255),
            Color.TRANSPARENT,
            Shader.TileMode.CLAMP
        )
        rimPaint.color = Color.argb(if (darkMode) 110 else 170, 255, 255, 255)
        glyphPaint.strokeWidth = w * 0.072f
    }

    override fun onDraw(canvas: Canvas) {
        super.onDraw(canvas)
        val w = width.toFloat()
        val h = height.toFloat()
        if (w <= 0f || h <= 0f) return
        val r = w * 0.28f
        val inset = rimPaint.strokeWidth * 0.5f

        rect.set(inset, inset, w - inset, h - inset)
        canvas.drawRoundRect(rect, r, r, bgPaint)

        // 顶部液态弧面玻璃反光
        rect.set(w * 0.08f, h * 0.06f, w * 0.92f, h * 0.52f)
        canvas.drawRoundRect(rect, r * 0.7f, r * 0.7f, glossPaint)

        // 外玻璃描边
        rect.set(inset, inset, w - inset, h - inset)
        canvas.drawRoundRect(rect, r, r, rimPaint)

        // 居中“双桥互传”专属几何符号：上下交错双向箭头弧线 + 两端节点
        glyphPath.reset()
        // 上弧（向右传输）
        glyphPath.moveTo(w * 0.25f, h * 0.44f)
        glyphPath.quadTo(w * 0.50f, h * 0.23f, w * 0.74f, h * 0.42f)
        glyphPath.moveTo(w * 0.64f, h * 0.34f)
        glyphPath.lineTo(w * 0.75f, h * 0.42f)
        glyphPath.lineTo(w * 0.64f, h * 0.49f)
        // 下弧（向左回传）
        glyphPath.moveTo(w * 0.75f, h * 0.58f)
        glyphPath.quadTo(w * 0.50f, h * 0.78f, w * 0.26f, h * 0.60f)
        glyphPath.moveTo(w * 0.36f, h * 0.53f)
        glyphPath.lineTo(w * 0.25f, h * 0.60f)
        glyphPath.lineTo(w * 0.36f, h * 0.68f)
        canvas.drawPath(glyphPath, glyphPaint)

        // 中心微光连接点
        canvas.drawCircle(w * 0.50f, h * 0.51f, w * 0.048f, dotPaint)
    }
}
