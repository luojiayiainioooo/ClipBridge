package com.clipbridge.app.ui

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.AlertDialog
import android.content.ComponentName
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.BitmapFactory
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.text.Editable
import android.text.TextUtils
import android.text.TextWatcher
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
import com.clipbridge.app.clip.ClipboardWriter
import com.clipbridge.app.data.AppPrefs
import com.clipbridge.app.data.CryptoUtil
import com.clipbridge.app.data.EchoGuard
import com.clipbridge.app.data.HistoryItem
import com.clipbridge.app.data.HistoryStore
import com.clipbridge.app.net.LanDiscoverer
import com.clipbridge.app.net.SyncWebSocketClient
import com.clipbridge.app.net.pairWithPC
import com.clipbridge.app.service.ServiceStatus
import com.clipbridge.app.service.SyncForegroundService
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import rikka.shizuku.Shizuku
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class MainActivity : Activity() {

    private val uiScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    private companion object {
        val COLOR_BG = Color.parseColor("#F2F2F7")
        val COLOR_SURFACE = Color.parseColor("#FFFFFF")
        val COLOR_FIELD = Color.parseColor("#E5E5EA")
        val COLOR_SEPARATOR = Color.parseColor("#E5E5EA")
        val COLOR_TEXT_PRIMARY = Color.parseColor("#000000")
        val COLOR_TEXT_SECONDARY = Color.parseColor("#8E8E93")
        val COLOR_BLUE = Color.parseColor("#007AFF")
        val COLOR_GREEN = Color.parseColor("#34C759")
        val COLOR_ORANGE = Color.parseColor("#FF9500")
        val COLOR_RED = Color.parseColor("#FF3B30")
    }

    private lateinit var prefs: AppPrefs
    private lateinit var writer: ClipboardWriter

    private lateinit var dotView: View
    private lateinit var statusTitle: TextView
    private lateinit var statusSub: TextView
    private lateinit var btnSettingsToggle: TextView
    private lateinit var btnPause: TextView
    private lateinit var btnPrivGrant: TextView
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
        HistoryStore.init(this)
        prefs = AppPrefs(this)
        writer = ClipboardWriter(this)
        settingsExpanded = !prefs.isPaired
        Shizuku.addRequestPermissionResultListener(shizukuPermListener)

        window.statusBarColor = COLOR_BG
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
            @Suppress("DEPRECATION")
            window.decorView.systemUiVisibility = View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR
        }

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

    override fun onDestroy() {
        super.onDestroy()
        uiScope.cancel()
        Shizuku.removeRequestPermissionResultListener(shizukuPermListener)
    }

    private fun buildRootView(): View {
        val scroll = ScrollView(this).apply {
            setBackgroundColor(COLOR_BG)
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

        // Top Navigation Bar (Apple Large Title + subtle right action)
        val navRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(dp(4), dp(4), dp(4), dp(14))
        }
        navRow.addView(TextView(this).apply {
            text = "ClipBridge"
            textSize = 28f
            letterSpacing = -0.02f
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_TEXT_PRIMARY)
            layoutParams = LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f)
        })
        btnSettingsToggle = TextView(this).apply {
            text = if (settingsExpanded) "完成" else "设置"
            textSize = 15f
            gravity = Gravity.CENTER
            minWidth = dp(48)
            minHeight = dp(44)
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_BLUE)
            setPadding(dp(14), dp(10), dp(6), dp(10))
            applyPressFeedback(this)
            setOnClickListener {
                settingsExpanded = !settingsExpanded
                settingsDrawer.visibility = if (settingsExpanded) View.VISIBLE else View.GONE
                text = if (settingsExpanded) "完成" else "设置"
            }
        }
        navRow.addView(btnSettingsToggle)
        root.addView(navRow)

        // Status Grouped Surface
        val statusCard = makeGroupedSurface()
        val topRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        dotView = View(this).apply {
            layoutParams = LinearLayout.LayoutParams(dp(9), dp(9)).apply { marginEnd = dp(10) }
            background = circleDrawable(COLOR_TEXT_SECONDARY)
        }
        statusTitle = TextView(this).apply {
            text = if (prefs.isPaired) "等待连入 WiFi" else "尚未配对电脑"
            textSize = 17f
            setTypeface(Typeface.DEFAULT_BOLD)
            setTextColor(COLOR_TEXT_PRIMARY)
        }
        topRow.addView(dotView)
        topRow.addView(statusTitle)
        statusCard.addView(topRow)

        statusSub = TextView(this).apply {
            text = if (prefs.isPaired) "${prefs.pcName} · ${prefs.lastPcIp}:${prefs.lastPcPort}" else "轻点右上角设置完成局域网配对"
            textSize = 12f
            setTextColor(COLOR_TEXT_SECONDARY)
            setPadding(dp(19), dp(4), 0, dp(14))
        }
        statusCard.addView(statusSub)

        // Compact iOS Pill Action Bar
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
        actionRow.addView(btnPause, weightedParams())
        actionRow.addView(btnReconnect, weightedParams(dp(8)))
        actionRow.addView(btnSend, weightedParams(dp(8)))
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
        settingsDrawer.addView(keepCard, groupParams())

        root.addView(settingsDrawer)

        // History Section (Primary Focus)
        tvHistoryHeader = makeSectionLabel("历史记录")
        root.addView(tvHistoryHeader)

        etSearch = EditText(this).apply {
            hint = "搜索剪贴板历史"
            textSize = 15f
            setTextColor(COLOR_TEXT_PRIMARY)
            setHintTextColor(COLOR_TEXT_SECONDARY)
            setSingleLine(true)
            setPadding(dp(14), dp(10), dp(14), dp(10))
            background = roundedRect(COLOR_FIELD, dp(10))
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
                bottomMargin = dp(12)
            }
        )

        val histCard = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            background = roundedRect(COLOR_SURFACE, dp(16))
        }
        historyContainer = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        histCard.addView(historyContainer)
        root.addView(histCard, groupParams())

        return scroll
    }

    private fun updateStatusUi(st: ServiceStatus) {
        val dotColor = when {
            st.sleeping -> COLOR_ORANGE
            st.paused -> COLOR_ORANGE
            st.state == SyncWebSocketClient.State.CONNECTED -> COLOR_GREEN
            else -> COLOR_TEXT_SECONDARY
        }
        dotView.background = circleDrawable(dotColor)
        statusTitle.text = when {
            !prefs.isPaired -> "尚未配对电脑"
            st.sleeping -> "已休眠 · 离家省电中"
            st.paused -> "同步已暂停"
            st.state == SyncWebSocketClient.State.CONNECTED -> "已连接 · ${st.pcName.ifEmpty { "Windows" }}"
            st.state == SyncWebSocketClient.State.CONNECTING -> "正在连接电脑"
            else -> "等待连入 WiFi"
        }
        statusSub.text = when {
            !prefs.isPaired -> "轻点右上角设置完成局域网配对"
            st.sleeping -> "当前未连接 WiFi，回到家连入 WiFi 后自动唤醒"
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
            if (item.type == "image" && item.imagePath != null && File(item.imagePath).exists()) {
                val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
                BitmapFactory.decodeFile(item.imagePath, bounds)
                var sample = 1
                while (bounds.outWidth / sample > 480 || bounds.outHeight / sample > 480) {
                    sample *= 2
                }
                val bmp = BitmapFactory.decodeFile(item.imagePath, BitmapFactory.Options().apply { inSampleSize = sample })
                if (bmp != null) {
                    row.addView(ImageView(this).apply {
                        setImageBitmap(bmp)
                        adjustViewBounds = true
                        maxHeight = dp(120)
                    })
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
            row.addView(TextView(this).apply {
                text = "${fmt.format(Date(item.timestamp * 1000))} · ${item.origin.ifEmpty { "本机" }}"
                textSize = 12f
                setTextColor(COLOR_TEXT_SECONDARY)
                setPadding(0, dp(4), 0, 0)
            })
            historyContainer.addView(row)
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
            ActivityCompat.requestPermissions(this, arrayOf(Manifest.permission.POST_NOTIFICATIONS), 2001)
        }
    }

    private fun openBatteryUnrestricted() {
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
        try {
            val intent = Intent().apply {
                component = ComponentName("com.miui.securitycenter", "com.miui.permcenter.autostart.AutoStartManagementActivity")
            }
            startActivity(intent)
        } catch (_: Throwable) {
            openAppDetails()
        }
    }

    private fun openAppDetails() {
        startActivity(Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:$packageName")))
    }

    private fun makeGroupedSurface(): LinearLayout = LinearLayout(this).apply {
        orientation = LinearLayout.VERTICAL
        background = roundedRect(COLOR_SURFACE, dp(16))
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
        textSize = 15f
        gravity = Gravity.CENTER
        setTypeface(Typeface.DEFAULT_BOLD)
        setTextColor(textColor)
        setPadding(dp(12), dp(10), dp(12), dp(10))
        background = roundedRect(if (filled) COLOR_BLUE else COLOR_BG, dp(10))
        applyPressFeedback(this)
        setOnClickListener { onClick() }
    }

    private fun makeInputField(hintText: String, initial: String): EditText = EditText(this).apply {
        hint = hintText
        setText(initial)
        textSize = 15f
        setTextColor(COLOR_TEXT_PRIMARY)
        setHintTextColor(COLOR_TEXT_SECONDARY)
        setSingleLine(true)
        setPadding(dp(12), dp(10), dp(12), dp(10))
        background = roundedRect(COLOR_BG, dp(10))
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
