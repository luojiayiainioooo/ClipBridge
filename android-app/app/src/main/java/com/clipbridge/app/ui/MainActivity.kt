package com.clipbridge.app.ui

import android.Manifest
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
import android.text.TextWatcher
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.*
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.lifecycle.lifecycleScope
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
import com.google.android.material.button.MaterialButton
import com.google.android.material.card.MaterialCardView
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import rikka.shizuku.Shizuku
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

class MainActivity : AppCompatActivity() {

    private lateinit var prefs: AppPrefs
    private lateinit var writer: ClipboardWriter

    private lateinit var dotView: View
    private lateinit var statusTitle: TextView
    private lateinit var statusSub: TextView
    private lateinit var shizukuBadge: TextView
    private lateinit var btnShizuku: MaterialButton
    private lateinit var btnPause: MaterialButton
    private lateinit var pairSection: LinearLayout
    private lateinit var etIp: EditText
    private lateinit var etPort: EditText
    private lateinit var etCode: EditText
    private lateinit var tvDiscoverInfo: TextView
    private lateinit var tvHistoryTitle: TextView
    private lateinit var etSearch: EditText
    private lateinit var historyContainer: LinearLayout

    private var discoveredCertFp: String = ""

    private val shizukuPermListener = Shizuku.OnRequestPermissionResultListener { _, grantResult ->
        if (grantResult == PackageManager.PERMISSION_GRANTED) {
            toast("Shizuku 授权成功，已开启后台无感监听")
            startSyncService(SyncForegroundService.ACTION_START)
        } else {
            toast("未获得 Shizuku 权限，将使用降级模式")
        }
        refreshShizukuUi()
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        HistoryStore.init(this)
        prefs = AppPrefs(this)
        writer = ClipboardWriter(this)
        Shizuku.addRequestPermissionResultListener(shizukuPermListener)

        setContentView(buildRootView())
        requestNotificationPermissionIfNeeded()

        if (prefs.isPaired) {
            startSyncService(SyncForegroundService.ACTION_START)
        }

        lifecycleScope.launch {
            SyncForegroundService.status.collectLatest { st ->
                updateStatusUi(st)
            }
        }
        lifecycleScope.launch {
            HistoryStore.items.collectLatest { list ->
                renderHistory(list)
            }
        }
        lifecycleScope.launch {
            HistoryStore.totalCount.collectLatest { count ->
                tvHistoryTitle.text = "剪贴板历史 · 共 $count 条（无限制，点击重新复制）"
            }
        }
        refreshShizukuUi()
    }

    override fun onDestroy() {
        super.onDestroy()
        Shizuku.removeRequestPermissionResultListener(shizukuPermListener)
    }

    private fun buildRootView(): View {
        val scroll = ScrollView(this).apply {
            setBackgroundColor(Color.parseColor("#F8FAFC"))
        }
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            val p = dp(16)
            setPadding(p, dp(24), p, dp(32))
        }
        scroll.addView(root)

        // Header
        root.addView(TextView(this).apply {
            text = "ClipBridge"
            textSize = 24f
            setTypeface(null, Typeface.BOLD)
            setTextColor(Color.parseColor("#0F172A"))
        })
        root.addView(TextView(this).apply {
            text = "红米 ↔ Windows 极简 WiFi 自动剪贴板同步"
            textSize = 13f
            setTextColor(Color.parseColor("#64748B"))
            setPadding(0, dp(2), 0, dp(16))
        })

        // Status Card
        val statusCard = makeCard()
        val statusCol = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val topRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
        }
        dotView = View(this).apply {
            layoutParams = LinearLayout.LayoutParams(dp(12), dp(12)).apply { marginEnd = dp(10) }
            background = circleDrawable("#94A3B8")
        }
        statusTitle = TextView(this).apply {
            text = if (prefs.isPaired) "等待连入 WiFi 自动连接…" else "尚未配对电脑"
            textSize = 16f
            setTypeface(null, Typeface.BOLD)
            setTextColor(Color.parseColor("#0F172A"))
        }
        topRow.addView(dotView)
        topRow.addView(statusTitle)
        statusCol.addView(topRow)

        statusSub = TextView(this).apply {
            text = if (prefs.isPaired) "已绑定: ${prefs.pcName} (${prefs.lastPcIp}:${prefs.lastPcPort})" else "在电脑端开启配对后，点击下方自动搜索"
            textSize = 13f
            setTextColor(Color.parseColor("#64748B"))
            setPadding(0, dp(6), 0, dp(10))
        }
        statusCol.addView(statusSub)

        shizukuBadge = TextView(this).apply {
            textSize = 12f
            setPadding(0, 0, 0, dp(10))
        }
        statusCol.addView(shizukuBadge)

        val actionRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        btnPause = MaterialButton(this).apply {
            text = "暂停同步"
            setOnClickListener { startSyncService(SyncForegroundService.ACTION_TOGGLE_PAUSE) }
        }
        val btnReconnect = MaterialButton(this).apply {
            text = "立即重连"
            setOnClickListener { startSyncService(SyncForegroundService.ACTION_RECONNECT) }
        }
        val btnManual = MaterialButton(this).apply {
            text = "发剪贴板"
            setOnClickListener { startSyncService(SyncForegroundService.ACTION_MANUAL_SEND) }
        }
        actionRow.addView(btnPause, weightedParams())
        actionRow.addView(btnReconnect, weightedParams(dp(8)))
        actionRow.addView(btnManual, weightedParams(dp(8)))
        statusCol.addView(actionRow)

        btnShizuku = MaterialButton(this).apply {
            text = "授权 Root / Shizuku (后台无感秒同步)"
            setOnClickListener { requestRootOrShizukuPermission() }
        }
        statusCol.addView(btnShizuku, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = dp(8) })
        statusCard.addView(statusCol)
        root.addView(statusCard, cardParams())

        // Pairing Card
        val pairCard = makeCard()
        pairSection = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        pairSection.addView(TextView(this).apply {
            text = "电脑配对设置"
            textSize = 15f
            setTypeface(null, Typeface.BOLD)
            setTextColor(Color.parseColor("#0F172A"))
        })
        tvDiscoverInfo = TextView(this).apply {
            text = "在 Windows 托盘点「开启配对模式」后，点下方自动搜索"
            textSize = 12f
            setTextColor(Color.parseColor("#64748B"))
            setPadding(0, dp(4), 0, dp(10))
        }
        pairSection.addView(tvDiscoverInfo)

        val btnDiscover = MaterialButton(this).apply {
            text = "自动搜索正在配对的电脑"
            setOnClickListener { discoverPairingPc() }
        }
        pairSection.addView(btnDiscover)

        etIp = EditText(this).apply {
            hint = "电脑局域网 IP (自动填充，如 192.168.1.10)"
            setText(prefs.lastPcIp)
        }
        etPort = EditText(this).apply {
            hint = "端口 (默认 28474)"
            setText(prefs.lastPcPort.toString())
        }
        etCode = EditText(this).apply {
            hint = "电脑端显示的 6 位配对码"
        }
        pairSection.addView(etIp)
        pairSection.addView(etPort)
        pairSection.addView(etCode)

        val pairBtnRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        val btnPair = MaterialButton(this).apply {
            text = "配对并连接"
            setOnClickListener { performPairing() }
        }
        val btnUnpair = MaterialButton(this).apply {
            text = "解除配对"
            setOnClickListener {
                prefs.clearPairing()
                HistoryStore.clear()
                runCatching { File(cacheDir, "clip_images").deleteRecursively() }
                startSyncService(SyncForegroundService.ACTION_STOP)
                toast("已解除配对并清除本地缓存")
            }
        }
        pairBtnRow.addView(btnPair, weightedParams())
        pairBtnRow.addView(btnUnpair, weightedParams(dp(8)))
        pairSection.addView(pairBtnRow, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = dp(8) })
        pairCard.addView(pairSection)
        root.addView(pairCard, cardParams())

        // HyperOS Keep-Alive Guide Card
        val keepCard = makeCard()
        val keepCol = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        keepCol.addView(TextView(this).apply {
            text = "澎湃 OS / MIUI 防杀后台一键配置"
            textSize = 15f
            setTypeface(null, Typeface.BOLD)
            setTextColor(Color.parseColor("#0F172A"))
        })
        keepCol.addView(TextView(this).apply {
            text = "开启「省电无限制」与「自启动」后，手机连上 WiFi 即可后台秒连不断线"
            textSize = 12f
            setTextColor(Color.parseColor("#64748B"))
            setPadding(0, dp(4), 0, dp(10))
        })
        val keepRow = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        keepRow.addView(MaterialButton(this).apply {
            text = "电池无限制"
            setOnClickListener { openBatteryUnrestricted() }
        }, weightedParams())
        keepRow.addView(MaterialButton(this).apply {
            text = "允许自启动"
            setOnClickListener { openXiaomiAutoStart() }
        }, weightedParams(dp(8)))
        keepCol.addView(keepRow)
        keepCard.addView(keepCol)
        root.addView(keepCard, cardParams())

        // History Card
        val histCard = makeCard()
        val histWrap = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        tvHistoryTitle = TextView(this).apply {
            text = "剪贴板历史（无限制，点击重新复制）"
            textSize = 15f
            setTypeface(null, Typeface.BOLD)
            setTextColor(Color.parseColor("#0F172A"))
            setPadding(0, 0, 0, dp(8))
        }
        histWrap.addView(tvHistoryTitle)
        etSearch = EditText(this).apply {
            hint = "搜索历史剪贴板内容或来源设备…"
            textSize = 14f
            setSingleLine(true)
            setPadding(dp(12), dp(10), dp(12), dp(10))
            background = GradientDrawable().apply {
                setColor(Color.parseColor("#F1F5F9"))
                cornerRadius = dp(10).toFloat()
            }
            addTextChangedListener(object : TextWatcher {
                override fun beforeTextChanged(s: CharSequence?, start: Int, count: Int, after: Int) {}
                override fun onTextChanged(s: CharSequence?, start: Int, before: Int, count: Int) {
                    HistoryStore.setSearchQuery(s?.toString().orEmpty())
                }
                override fun afterTextChanged(s: Editable?) {}
            })
        }
        histWrap.addView(etSearch, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { bottomMargin = dp(10) })
        historyContainer = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        histWrap.addView(historyContainer)
        histCard.addView(histWrap)
        root.addView(histCard, cardParams())

        return scroll
    }

    private fun updateStatusUi(st: ServiceStatus) {
        val colorHex = when {
            st.paused -> "#F59E0B"
            st.state == SyncWebSocketClient.State.CONNECTED -> "#10B981"
            else -> "#94A3B8"
        }
        dotView.background = circleDrawable(colorHex)
        statusTitle.text = when {
            !prefs.isPaired -> "尚未配对电脑"
            st.paused -> "同步已暂停"
            st.state == SyncWebSocketClient.State.CONNECTED -> "已连接 · ${st.pcName}"
            st.state == SyncWebSocketClient.State.CONNECTING -> "正在自动连接电脑…"
            else -> "等待连入 WiFi 自动连接…"
        }
        statusSub.text = if (st.pcIp.isNotEmpty()) "局域网地址: ${st.pcIp}" else "确保手机与电脑在同一 WiFi 下"
        btnPause.text = if (st.paused) "恢复同步" else "暂停同步"
        refreshShizukuUi()
    }

    private fun refreshShizukuUi() {
        val svcActive = SyncForegroundService.status.value.shizukuActive
        val binderAlive = try { Shizuku.pingBinder() } catch (_: Throwable) { false }
        val granted = svcActive || (binderAlive && try {
            Shizuku.checkSelfPermission() == PackageManager.PERMISSION_GRANTED
        } catch (_: Throwable) { false })

        if (granted) {
            shizukuBadge.text = "✅ Root / Shizuku 后台无感监听已启用"
            shizukuBadge.setTextColor(Color.parseColor("#059669"))
            btnShizuku.visibility = View.GONE
        } else {
            shizukuBadge.text = "⚠️ 点击下方授权 Root（推荐）或 Shizuku 开启后台无感同步"
            shizukuBadge.setTextColor(Color.parseColor("#D97706"))
            btnShizuku.visibility = View.VISIBLE
        }
    }

    private fun requestRootOrShizukuPermission() {
        lifecycleScope.launch {
            val rootOk = withContext(Dispatchers.IO) {
                runCatching {
                    val p = ProcessBuilder("su", "-c", "id").redirectErrorStream(true).start()
                    val out = p.inputStream.bufferedReader().readText()
                    p.waitFor()
                    out.contains("uid=0")
                }.getOrDefault(false)
            }
            if (rootOk) {
                toast("✅ Root 授权成功！已启用原生后台无感监听")
                startSyncService(SyncForegroundService.ACTION_START)
                refreshShizukuUi()
                return@launch
            }
            val alive = try { Shizuku.pingBinder() } catch (_: Throwable) { false }
            if (!alive) {
                toast("请在 KernelSU/Magisk 中允许 ClipBridge 获取 Root 权限，或启动 Shizuku")
                return@launch
            }
            if (Shizuku.checkSelfPermission() == PackageManager.PERMISSION_GRANTED) {
                refreshShizukuUi()
                return@launch
            }
            Shizuku.requestPermission(1001)
        }
    }

    private fun discoverPairingPc() {
        tvDiscoverInfo.text = "正在扫描局域网中开启配对的电脑…"
        lifecycleScope.launch {
            val hash16 = CryptoUtil.deviceIdHash16(prefs.deviceId)
            val found = withContext(Dispatchers.IO) {
                LanDiscoverer(this@MainActivity).discover(hash16, 2500L)
            }
            if (found != null) {
                etIp.setText(found.ip)
                etPort.setText(found.port.toString())
                discoveredCertFp = found.certFp
                val fpShort = found.certFp.take(8).uppercase()
                tvDiscoverInfo.text = "✅ 找到电脑: ${found.pcName} (${found.ip}:${found.port})\n安全指纹: $fpShort（请与电脑配对页核对）"
            } else {
                tvDiscoverInfo.text = "❌ 未发现电脑，请确认电脑端已点「开启配对模式」且在同一 WiFi 下"
            }
        }
    }

    private fun performPairing() {
        val ip = etIp.text.toString().trim()
        val port = etPort.text.toString().trim().toIntOrNull() ?: 28474
        val code = etCode.text.toString().trim()
        if (ip.isEmpty() || code.length != 6) {
            toast("请先自动搜索电脑并输入 6 位配对码")
            return
        }
        if (discoveredCertFp.isEmpty()) {
            toast("请先点击「自动搜索正在配对的电脑」以安全获取证书指纹")
            return
        }
        val fpPreview = discoveredCertFp.take(16).uppercase().chunked(4).joinToString("-")
        androidx.appcompat.app.AlertDialog.Builder(this)
            .setTitle("核对电脑安全指纹")
            .setMessage("即将与 $ip:$port 建立加密绑定。\n\n证书指纹前 16 位：\n$fpPreview\n\n请确认与电脑配对页显示的指纹一致后继续。")
            .setPositiveButton("指纹一致，确认配对") { _, _ ->
                executePairing(ip, port, code)
            }
            .setNegativeButton("取消", null)
            .show()
    }

    private fun executePairing(ip: String, port: Int, code: String) {
        lifecycleScope.launch {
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
                toast("配对成功！已连接 ${pr.pcName}")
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
                text = "暂无记录，在电脑或手机复制文字/截图即可自动同步"
                textSize = 13f
                setTextColor(Color.parseColor("#94A3B8"))
            })
            return
        }
        val fmt = SimpleDateFormat("HH:mm:ss", Locale.getDefault())
        for (item in items) {
            val row = LinearLayout(this).apply {
                orientation = LinearLayout.VERTICAL
                setPadding(dp(10), dp(10), dp(10), dp(10))
                background = GradientDrawable().apply {
                    setColor(Color.parseColor("#F1F5F9"))
                    cornerRadius = dp(10).toFloat()
                }
                setOnClickListener {
                    EchoGuard.markApplied(item.hash)
                    if (item.type == "text" && item.text != null) {
                        writer.writeText(item.text)
                        toast("已重新复制到剪贴板")
                    } else if (item.type == "image" && item.imagePath != null) {
                        val f = File(item.imagePath)
                        if (f.exists()) {
                            writer.writeImagePng(f.readBytes())
                            toast("图片已重新复制到剪贴板")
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
                    text = (item.text ?: "").take(160)
                    textSize = 14f
                    setTextColor(Color.parseColor("#0F172A"))
                })
            }
            row.addView(TextView(this).apply {
                text = "${fmt.format(Date(item.timestamp * 1000))} · ${item.origin}"
                textSize = 11f
                setTextColor(Color.parseColor("#64748B"))
                setPadding(0, dp(4), 0, 0)
            })
            historyContainer.addView(row, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { bottomMargin = dp(8) })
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

    private fun makeCard(): MaterialCardView = MaterialCardView(this).apply {
        radius = dp(14).toFloat()
        cardElevation = dp(1).toFloat()
        setCardBackgroundColor(Color.WHITE)
        setContentPadding(dp(16), dp(16), dp(16), dp(16))
    }

    private fun cardParams() = LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
        bottomMargin = dp(14)
    }

    private fun weightedParams(marginStartPx: Int = 0) = LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply {
        marginStart = marginStartPx
    }

    private fun circleDrawable(hex: String) = GradientDrawable().apply {
        shape = GradientDrawable.OVAL
        setColor(Color.parseColor(hex))
    }

    private fun dp(v: Int): Int = (v * resources.displayMetrics.density).toInt()
    private fun toast(msg: String) = Toast.makeText(this, msg, Toast.LENGTH_SHORT).show()
}
