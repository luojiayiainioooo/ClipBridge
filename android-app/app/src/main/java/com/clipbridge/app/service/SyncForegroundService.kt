package com.clipbridge.app.service

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.ComponentCallbacks2
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.Uri
import android.os.Build
import android.os.IBinder
import android.widget.Toast
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import com.clipbridge.app.clip.ClipPayload
import com.clipbridge.app.clip.ClipboardWriter
import com.clipbridge.app.clip.ShizukuClipboardMonitor
import com.clipbridge.app.data.AppPrefs
import com.clipbridge.app.data.CryptoUtil
import com.clipbridge.app.data.EchoGuard
import com.clipbridge.app.data.HistoryItem
import com.clipbridge.app.data.HistoryStore
import com.clipbridge.app.net.FileDownloader
import com.clipbridge.app.net.FileUploader
import com.clipbridge.app.net.LanDiscoverer
import com.clipbridge.app.net.PendingUpload
import com.clipbridge.app.net.SyncWebSocketClient
import com.clipbridge.app.ui.MainActivity
import kotlinx.coroutines.*
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import java.util.UUID
import java.util.concurrent.atomic.AtomicInteger

data class ServiceStatus(
    val state: SyncWebSocketClient.State = SyncWebSocketClient.State.DISCONNECTED,
    val pcName: String = "",
    val pcIp: String = "",
    val shizukuActive: Boolean = false,
    val paused: Boolean = false,
    val sleeping: Boolean = false,
    val wifiAvailable: Boolean = false,
    val authRejected: Boolean = false
)

class SyncForegroundService : Service() {

    companion object {
        const val ACTION_START = "com.clipbridge.app.action.START"
        const val ACTION_TOGGLE_PAUSE = "com.clipbridge.app.action.TOGGLE_PAUSE"
        const val ACTION_MANUAL_SEND = "com.clipbridge.app.action.MANUAL_SEND"
        const val ACTION_RECONNECT = "com.clipbridge.app.action.RECONNECT"
        const val ACTION_UPLOAD_FILES = "com.clipbridge.app.action.UPLOAD_FILES"
        const val ACTION_STOP = "com.clipbridge.app.action.STOP"

        private const val CHANNEL_ID = "clipbridge_sync"
        private const val TRANSFER_CHANNEL_ID = "clipbridge_file_transfer"
        private const val NOTIFICATION_ID = 2001
        private val transferNotifCounter = AtomicInteger(3000)

        private val _status = MutableStateFlow(ServiceStatus())
        val status: StateFlow<ServiceStatus> = _status.asStateFlow()

        private val uploadQueue = Channel<List<PendingUpload>>(capacity = 8)

        fun enqueueUploads(batch: List<PendingUpload>): Boolean {
            if (batch.isEmpty()) return false
            val ok = uploadQueue.trySend(batch).isSuccess
            if (!ok) {
                batch.forEach { runCatching { it.pfd.close() } }
            }
            return ok
        }
    }

    private lateinit var prefs: AppPrefs
    private lateinit var writer: ClipboardWriter
    private lateinit var monitor: ShizukuClipboardMonitor
    private lateinit var discoverer: LanDiscoverer
    private val wsClient = SyncWebSocketClient()

    @OptIn(ExperimentalCoroutinesApi::class)
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO.limitedParallelism(2))
    private var connectLoopJob: Job? = null
    private var networkCallback: ConnectivityManager.NetworkCallback? = null

    @Volatile private var wifiAvailable = false
    @Volatile private var sleeping = false
    @Volatile private var userStopped = false
    @Volatile private var currentIp = ""

    override fun onCreate() {
        super.onCreate()
        // 纯后台拉起时不把历史记录载入内存，仅在打开 MainActivity 时按需加载。
        HistoryStore.init(this, loadList = false)
        prefs = AppPrefs(this)
        writer = ClipboardWriter(this)
        discoverer = LanDiscoverer(this)
        monitor = ShizukuClipboardMonitor(
            context = this,
            onPrivilegeChanged = { publishStatus(wsClient.state.value) },
            onClipChanged = { payload -> handleLocalClip(payload) }
        )
        createNotificationChannel()
        startForegroundInternal()
        WifiWakeScheduler.armAll(this)
        registerWifiWatchdog()
        if (wifiAvailable) {
            monitor.start()
        } else {
            enterOutdoorSleep()
        }

        scope.launch {
            wsClient.state.collect { st ->
                publishStatus(st)
            }
        }
        scope.launch {
            for (batch in uploadQueue) {
                processUploadBatch(batch)
            }
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                userStopped = true
                WifiWakeScheduler.cancelAll(this)
                wsClient.disconnect()
                stopSelf()
                return START_NOT_STICKY
            }
            ACTION_TOGGLE_PAUSE -> {
                prefs.paused = !prefs.paused
                publishStatus(wsClient.state.value)
            }
            ACTION_MANUAL_SEND -> {
                scope.launch { monitor.manualReadAndEmit() }
            }
            ACTION_RECONNECT -> {
                wifiAvailable = WifiWakeScheduler.isOnWifi(this)
                if (wifiAvailable) {
                    sleeping = false
                    monitor.start()
                    triggerConnectNow()
                } else {
                    enterOutdoorSleep()
                }
            }
            ACTION_UPLOAD_FILES -> {
                // Upload queue is already populated via companion enqueueUploads(); foreground service keeps process alive.
            }
            else -> {
                wifiAvailable = WifiWakeScheduler.isOnWifi(this)
                if (wifiAvailable) {
                    wakeFromSleep()
                } else {
                    enterOutdoorSleep()
                }
            }
        }
        publishStatus(wsClient.state.value)
        return START_STICKY
    }

    override fun onTaskRemoved(rootIntent: Intent?) {
        super.onTaskRemoved(rootIntent)
        // 用户划掉或关闭界面任务时，后台同步服务保持独立运行并补挂 WiFi 唤醒兜底。
        if (prefs.isPaired && !userStopped) {
            WifiWakeScheduler.armAll(this)
            WifiWakeScheduler.scheduleWifiWakeJob(this, 1_500L)
        }
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        // Android 15+ dataSync 前台服务 6 小时配额到期前，预约 JobScheduler 3 秒后无缝重启。
        if (prefs.isPaired && !userStopped) {
            WifiWakeScheduler.scheduleWifiWakeJob(this, 3_000L)
        }
        stopSelf(startId)
    }

    override fun onTrimMemory(level: Int) {
        super.onTrimMemory(level)
        if (level >= ComponentCallbacks2.TRIM_MEMORY_UI_HIDDEN) {
            performMemoryOptimization()
        }
    }

    override fun onLowMemory() {
        super.onLowMemory()
        performMemoryOptimization()
    }

    private fun performMemoryOptimization() {
        HistoryStore.releaseUiCache()
        EchoGuard.pruneExpired()
        wsClient.trimIdleResources()
    }

    override fun onDestroy() {
        super.onDestroy()
        unregisterWifiWatchdog()
        connectLoopJob?.cancel()
        monitor.destroy()
        wsClient.disconnect()
        scope.cancel()
        _status.value = ServiceStatus()
        if (prefs.isPaired && !userStopped) {
            WifiWakeScheduler.scheduleWifiWakeJob(this, 2_000L)
        }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    private fun registerWifiWatchdog() {
        val cm = getSystemService(CONNECTIVITY_SERVICE) as ConnectivityManager
        val activeNet = cm.activeNetwork
        val caps = activeNet?.let { cm.getNetworkCapabilities(it) }
        wifiAvailable = caps?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true

        val cb = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                wifiAvailable = true
                wakeFromSleep()
            }

            override fun onCapabilitiesChanged(network: Network, networkCapabilities: NetworkCapabilities) {
                val isWifi = networkCapabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)
                wifiAvailable = isWifi
                if (isWifi) {
                    if (sleeping || wsClient.state.value == SyncWebSocketClient.State.DISCONNECTED) {
                        wakeFromSleep()
                    }
                } else if (!sleeping) {
                    enterOutdoorSleep()
                }
            }

            override fun onLost(network: Network) {
                val cur = cm.activeNetwork?.let { cm.getNetworkCapabilities(it) }
                wifiAvailable = cur?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true
                if (!wifiAvailable) {
                    enterOutdoorSleep()
                }
            }
        }
        networkCallback = cb
        val req = NetworkRequest.Builder()
            .addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
            .build()
        runCatching { cm.registerNetworkCallback(req, cb) }
    }

    private fun unregisterWifiWatchdog() {
        val cb = networkCallback ?: return
        networkCallback = null
        val cm = getSystemService(CONNECTIVITY_SERVICE) as ConnectivityManager
        runCatching { cm.unregisterNetworkCallback(cb) }
    }

    private fun enterOutdoorSleep() {
        sleeping = true
        connectLoopJob?.cancel()
        connectLoopJob = null
        wsClient.disconnect()
        // Stop Root/Shizuku daemon when away from WiFi to achieve near-zero battery & RAM overhead.
        monitor.stop()
        // 预先向系统注册 WiFi 上线唤醒 Job 与 PendingIntent，即使户外期间被系统杀后台，回家连入 WiFi 也能自动拉起。
        WifiWakeScheduler.registerSystemWifiPendingIntent(this)
        WifiWakeScheduler.scheduleWifiWakeJob(this, 1_000L)
        publishStatus(SyncWebSocketClient.State.DISCONNECTED)
    }

    private fun wakeFromSleep() {
        sleeping = false
        monitor.start()
        if (prefs.isPaired && (wsClient.state.value != SyncWebSocketClient.State.CONNECTED || connectLoopJob?.isActive != true)) {
            triggerConnectNow()
        } else {
            publishStatus(wsClient.state.value)
        }
    }

    private fun triggerConnectNow() {
        if (!prefs.isPaired || !wifiAvailable || sleeping) return
        connectLoopJob?.cancel()
        connectLoopJob = scope.launch {
            var backoffMs = 1000L
            while (isActive && prefs.isPaired) {
                if (!wifiAvailable) {
                    delay(1500L)
                    continue
                }
                if (wsClient.state.value == SyncWebSocketClient.State.CONNECTED) {
                    delay(2000L)
                    continue
                }

                // Layer 1: Fast-Path direct connect to lastPcIp
                val lastIp = prefs.lastPcIp
                val lastPort = prefs.lastPcPort
                var connected = false
                if (lastIp.isNotEmpty()) {
                    connected = attemptConnect(lastIp, lastPort, 1800L)
                }

                // Layer 2 & 3: Parallel UDP broadcast + mDNS discovery
                if (!connected && isActive) {
                    val found = discoverer.discover(CryptoUtil.deviceIdHash16(prefs.deviceId), 2200L)
                    if (found != null && found.certFp.equals(prefs.pcCertFp, ignoreCase = true)) {
                        prefs.lastPcIp = found.ip
                        prefs.lastPcPort = found.port
                        if (found.pcName.isNotEmpty()) prefs.pcName = found.pcName
                        connected = attemptConnect(found.ip, found.port, 3500L)
                    }
                }

                if (connected) {
                    backoffMs = 1000L
                    // 纯事件挂起等待断线，彻底消除原先每 1.5 秒一次的无意义轮询唤醒。
                    wsClient.state.first { it != SyncWebSocketClient.State.CONNECTED }
                } else {
                    delay(backoffMs)
                    backoffMs = (backoffMs * 2).coerceAtMost(15000L)
                }
            }
        }
    }

    private suspend fun attemptConnect(ip: String, port: Int, waitMs: Long): Boolean {
        val certFp = prefs.pcCertFp
        val sharedKey = prefs.sharedKey
        val deviceId = prefs.deviceId
        if (certFp.isEmpty() || sharedKey.isEmpty()) return false

        currentIp = "$ip:$port"
        val result = CompletableDeferred<Boolean>()
        wsClient.connect(
            ip = ip,
            port = port,
            certFp = certFp,
            deviceId = deviceId,
            sharedKey = sharedKey,
            onText = { id, hash, origin, text ->
                if (!prefs.paused) {
                    val computed = CryptoUtil.clipHash("text", text.toByteArray(Charsets.UTF_8))
                    EchoGuard.markApplied(computed)
                    writer.writeText(text)
                    HistoryStore.add(
                        HistoryItem(
                            id = id.ifEmpty { UUID.randomUUID().toString() },
                            type = "text",
                            hash = computed,
                            origin = origin.ifEmpty { prefs.pcName },
                            text = text,
                            imagePath = null,
                            width = 0,
                            height = 0,
                            timestamp = System.currentTimeMillis() / 1000
                        )
                    )
                }
            },
            onImage = { id, hash, origin, png, w, h ->
                if (!prefs.paused) {
                    val computed = CryptoUtil.clipHash("image", png)
                    EchoGuard.markApplied(computed)
                    val path = writer.writeImagePng(png)
                    HistoryStore.add(
                        HistoryItem(
                            id = id.ifEmpty { UUID.randomUUID().toString() },
                            type = "image",
                            hash = computed,
                            origin = origin.ifEmpty { prefs.pcName },
                            text = null,
                            imagePath = path,
                            width = w,
                            height = h,
                            timestamp = System.currentTimeMillis() / 1000
                        )
                    )
                }
            },
            onFileOffer = { transferId, fileName, fileSize, sha256, origin ->
                scope.launch {
                    handleIncomingFileOffer(
                        ip = ip,
                        port = port,
                        certFp = certFp,
                        deviceId = deviceId,
                        sharedKey = sharedKey,
                        transferId = transferId,
                        fileName = fileName,
                        expectedSize = fileSize,
                        sha256 = sha256,
                        origin = origin
                    )
                }
            },
            onClosed = {
                if (!result.isCompleted) result.complete(false)
                publishStatus(SyncWebSocketClient.State.DISCONNECTED)
            }
        )

        val deadline = System.currentTimeMillis() + waitMs
        while (System.currentTimeMillis() < deadline && !result.isCompleted) {
            if (wsClient.state.value == SyncWebSocketClient.State.CONNECTED) {
                result.complete(true)
                break
            }
            delay(100L)
        }
        return if (result.isCompleted) result.await() else (wsClient.state.value == SyncWebSocketClient.State.CONNECTED)
    }

    private fun handleLocalClip(payload: ClipPayload) {
        if (prefs.paused || !prefs.isPaired) return
        val deviceId = prefs.deviceId
        if (payload.type == "text" && !payload.text.isNullOrEmpty()) {
            val raw = payload.text.toByteArray(Charsets.UTF_8)
            val hash = CryptoUtil.clipHash("text", raw)
            if (EchoGuard.shouldSuppress(hash)) return
            HistoryStore.add(
                HistoryItem(
                    id = UUID.randomUUID().toString(),
                    type = "text",
                    hash = hash,
                    origin = prefs.deviceName,
                    text = payload.text,
                    imagePath = null,
                    width = 0,
                    height = 0,
                    timestamp = System.currentTimeMillis() / 1000
                )
            )
            wsClient.sendText(deviceId, hash, payload.text)
        } else if (payload.type == "image" && payload.imagePng != null && payload.imagePng.isNotEmpty()) {
            val hash = CryptoUtil.clipHash("image", payload.imagePng)
            if (EchoGuard.shouldSuppress(hash)) return
            wsClient.sendImage(deviceId, hash, payload.imagePng, payload.width, payload.height)
        }
    }

    private fun publishStatus(st: SyncWebSocketClient.State) {
        val statusObj = ServiceStatus(
            state = st,
            pcName = prefs.pcName,
            pcIp = currentIp.ifEmpty { if (prefs.lastPcIp.isNotEmpty()) "${prefs.lastPcIp}:${prefs.lastPcPort}" else "" },
            shizukuActive = monitor.isShizukuAvailable(),
            paused = prefs.paused,
            sleeping = sleeping,
            wifiAvailable = wifiAvailable,
            authRejected = (st == SyncWebSocketClient.State.DISCONNECTED && (wsClient.lastFailureCode == 401 || wsClient.lastFailureCode == 403))
        )
        _status.value = statusObj
        val nm = getSystemService(NOTIFICATION_SERVICE) as NotificationManager
        nm.notify(NOTIFICATION_ID, buildNotification(statusObj))
    }

    private fun startForegroundInternal() {
        val notif = buildNotification(_status.value)
        runCatching {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
                ServiceCompat.startForeground(this, NOTIFICATION_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
            } else {
                startForeground(NOTIFICATION_ID, notif)
            }
        }.onFailure {
            if (prefs.isPaired && !userStopped) {
                WifiWakeScheduler.scheduleWifiWakeJob(this, 5_000L)
            }
            stopSelf()
        }
    }

    private fun createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val ch = NotificationChannel(CHANNEL_ID, "ClipBridge 同步服务", NotificationManager.IMPORTANCE_LOW).apply {
                description = "保持与电脑的 WiFi 剪贴板自动连接"
                setShowBadge(false)
            }
            val nm = getSystemService(NOTIFICATION_SERVICE) as NotificationManager
            nm.createNotificationChannel(ch)
        }
    }

    private fun buildNotification(st: ServiceStatus): Notification {
        val text = when {
            st.sleeping || !st.wifiAvailable -> "已休眠 · 离家省电中（连入 WiFi 自动唤醒）"
            st.paused -> "同步已暂停"
            st.state == SyncWebSocketClient.State.CONNECTED -> "已连接 · ${st.pcName} (${st.pcIp})"
            st.state == SyncWebSocketClient.State.CONNECTING -> "正在自动连接电脑…"
            st.authRejected -> "配对已失效，请重新配对"
            else -> "已连 WiFi · 未找到电脑"
        }
        val openIntent = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setSmallIcon(com.clipbridge.app.R.drawable.ic_stat_clipbridge)
            .setColor(0xFF0A84FF.toInt())
            .setContentTitle("ClipBridge")
            .setContentText(text)
            .setContentIntent(openIntent)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setSilent(true)
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .addAction(0, if (st.paused) "恢复" else "暂停", actionPendingIntent(ACTION_TOGGLE_PAUSE))
            .addAction(0, "发送剪贴板", actionPendingIntent(ACTION_MANUAL_SEND))
            .addAction(0, "重连", actionPendingIntent(ACTION_RECONNECT))
            .build()
    }

    private fun actionPendingIntent(action: String): PendingIntent {
        val intent = Intent(this, SyncForegroundService::class.java).setAction(action)
        return PendingIntent.getService(this, action.hashCode(), intent, PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
    }

    private suspend fun handleIncomingFileOffer(
        ip: String,
        port: Int,
        certFp: String,
        deviceId: String,
        sharedKey: String,
        transferId: String,
        fileName: String,
        expectedSize: Long,
        sha256: String,
        origin: String
    ) {
        TransferIslandNotifier.ensureChannel(this)
        val notifId = transferNotifCounter.incrementAndGet()
        val pcLabel = origin.ifEmpty { prefs.pcName.ifEmpty { "电脑" } }
        val openAppIntent = PendingIntent.getActivity(
            this,
            notifId,
            Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val tracker = TransferMetricsTracker(
            direction = TransferDirection.DOWNLOAD,
            peerLabel = pcLabel,
            fileCount = 1,
            initialTotalBytes = expectedSize
        )
        var firstNotif = true
        tracker.update(
            currentFileName = fileName,
            fileIndex = 1,
            transferredBytes = 0L,
            knownTotalBytes = expectedSize,
            force = true
        )?.let { snap ->
            TransferIslandNotifier.notifyProgress(this, notifId, snap, isFirstUpdate = true, contentIntent = openAppIntent)
            firstNotif = false
        }

        var lastBytes = 0L
        val res = FileDownloader.downloadToDownloads(
            context = this,
            ip = ip,
            port = port,
            certFp = certFp,
            deviceId = deviceId,
            sharedKey = sharedKey,
            transferId = transferId,
            rawFileName = fileName,
            expectedSha256 = sha256
        ) { done, total ->
            lastBytes = done
            val effectiveTotal = if (total > 0L) total else expectedSize
            val snap = tracker.update(
                currentFileName = fileName,
                fileIndex = 1,
                transferredBytes = done,
                knownTotalBytes = effectiveTotal,
                force = effectiveTotal > 0L && done >= effectiveTotal
            )
            if (snap != null) {
                TransferIslandNotifier.notifyProgress(
                    context = this,
                    notifId = notifId,
                    snapshot = snap,
                    isFirstUpdate = firstNotif,
                    contentIntent = openAppIntent
                )
                firstNotif = false
            }
        }

        val openIntent = if (res.ok && res.savedUri != null) {
            val view = Intent(Intent.ACTION_VIEW).apply {
                setDataAndType(res.savedUri, "*/*")
                addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            PendingIntent.getActivity(
                this, notifId, view,
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
        } else openAppIntent

        val finalBytes = if (lastBytes > 0L) lastBytes else expectedSize.coerceAtLeast(0L)
        val doneSummary = if (res.ok) {
            val avgSpeed = TransferFormatting.formatSpeed(tracker.averageSpeedBytesPerSec(finalBytes))
            val dur = TransferFormatting.formatDuration(tracker.elapsedMs())
            val sizePart = if (finalBytes > 0L) "${TransferFormatting.formatBytes(finalBytes)} · " else ""
            "${res.fileName} · ${sizePart}均速 $avgSpeed · $dur"
        } else {
            "${res.fileName} (${res.error})"
        }
        TransferIslandNotifier.notifyFinished(
            context = this,
            notifId = notifId,
            direction = TransferDirection.DOWNLOAD,
            ok = res.ok,
            title = if (res.ok) "已接收文件 · Downloads/ClipBridge" else "接收文件失败",
            summaryText = doneSummary,
            contentIntent = openIntent
        )
    }

    private suspend fun processUploadBatch(batch: List<PendingUpload>) {
        if (batch.isEmpty()) return
        TransferIslandNotifier.ensureChannel(this)
        val notifId = transferNotifCounter.incrementAndGet()
        val pcLabel = prefs.pcName.ifEmpty { "电脑" }
        val openAppIntent = PendingIntent.getActivity(
            this,
            notifId,
            Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val allKnownSizes = batch.all { it.totalSize > 0L }
        val batchTotalBytes = if (allKnownSizes) batch.sumOf { it.totalSize } else -1L
        val tracker = TransferMetricsTracker(
            direction = TransferDirection.UPLOAD,
            peerLabel = pcLabel,
            fileCount = batch.size,
            initialTotalBytes = batchTotalBytes
        )
        var firstNotif = true
        tracker.update(
            currentFileName = batch[0].fileName,
            fileIndex = 1,
            transferredBytes = 0L,
            knownTotalBytes = batchTotalBytes,
            force = true
        )?.let { snap ->
            TransferIslandNotifier.notifyProgress(this, notifId, snap, isFirstUpdate = true, contentIntent = openAppIntent)
            firstNotif = false
        }

        var okCount = 0
        var lastSavedName = ""
        var lastError = ""
        var completedBytes = 0L

        for ((idx, item) in batch.withIndex()) {
            var itemSentPeak = 0L
            val res = FileUploader.uploadPending(this, prefs, item) { sent, total ->
                if (sent > itemSentPeak) itemSentPeak = sent
                val aggTransferred = if (allKnownSizes) completedBytes + sent else sent
                val aggTotal = if (allKnownSizes) batchTotalBytes else total
                val snap = tracker.update(
                    currentFileName = item.fileName,
                    fileIndex = idx + 1,
                    transferredBytes = aggTransferred,
                    knownTotalBytes = aggTotal,
                    force = aggTotal > 0L && aggTransferred >= aggTotal
                )
                if (snap != null) {
                    TransferIslandNotifier.notifyProgress(
                        context = this,
                        notifId = notifId,
                        snapshot = snap,
                        isFirstUpdate = firstNotif,
                        contentIntent = openAppIntent
                    )
                    firstNotif = false
                }
            }
            res.onSuccess {
                okCount++
                lastSavedName = it.savedName
                completedBytes += if (it.size > 0L) it.size else itemSentPeak.coerceAtLeast(item.totalSize.coerceAtLeast(0L))
            }.onFailure {
                lastError = it.message ?: "传输失败"
                completedBytes += itemSentPeak
            }
        }

        val doneTitle: String
        val doneText: String
        if (okCount == batch.size) {
            val avgSpeed = TransferFormatting.formatSpeed(tracker.averageSpeedBytesPerSec(completedBytes))
            val dur = TransferFormatting.formatDuration(tracker.elapsedMs())
            val sizePart = if (completedBytes > 0L) "${TransferFormatting.formatBytes(completedBytes)} · " else ""
            doneTitle = "已发送到 $pcLabel 下载目录"
            val label = if (okCount == 1) lastSavedName else "共 $okCount 个文件"
            doneText = "$label · ${sizePart}均速 $avgSpeed · $dur"
        } else if (okCount > 0) {
            doneTitle = "部分文件发送成功 ($okCount/${batch.size})"
            doneText = lastError
        } else {
            doneTitle = "文件发送失败"
            doneText = lastError
        }

        TransferIslandNotifier.notifyFinished(
            context = this,
            notifId = notifId,
            direction = TransferDirection.UPLOAD,
            ok = okCount > 0,
            title = doneTitle,
            summaryText = doneText,
            contentIntent = openAppIntent
        )

        withContext(Dispatchers.Main) {
            Toast.makeText(applicationContext, "$doneTitle · $doneText", Toast.LENGTH_SHORT).show()
        }
    }
}
