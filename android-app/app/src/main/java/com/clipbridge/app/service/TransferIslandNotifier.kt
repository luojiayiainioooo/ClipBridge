package com.clipbridge.app.service

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.LinearGradient
import android.graphics.Paint
import android.graphics.Path
import android.graphics.RadialGradient
import android.graphics.RectF
import android.graphics.Shader
import android.graphics.drawable.Icon
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import com.clipbridge.app.R
import org.json.JSONObject
import java.util.Locale
import kotlin.math.max
import kotlin.math.roundToLong

enum class TransferDirection {
    UPLOAD,
    DOWNLOAD
}

data class TransferSnapshot(
    val direction: TransferDirection,
    val peerLabel: String,
    val currentFileName: String,
    val fileIndex: Int,
    val fileCount: Int,
    val transferredBytes: Long,
    val totalBytes: Long,
    val percent: Int,
    val indeterminate: Boolean,
    val speedBytesPerSec: Double,
    val etaSeconds: Long,
    val elapsedMs: Long
) {
    val speedText: String
        get() = TransferFormatting.formatSpeed(speedBytesPerSec)

    val etaText: String
        get() = TransferFormatting.formatEta(etaSeconds)

    val etaShortText: String
        get() = TransferFormatting.formatEtaShort(etaSeconds)

    val sizeProgressText: String
        get() = if (totalBytes > 0L) {
            "${TransferFormatting.formatBytes(transferredBytes)} / ${TransferFormatting.formatBytes(totalBytes)}"
        } else {
            TransferFormatting.formatBytes(transferredBytes)
        }

    /**
     * 状态栏灵动岛/实况胶囊紧凑短文（控制在 ~7 字符内，确保原生胶囊不截断）。
     */
    val chipText: String
        get() = when {
            indeterminate && speedBytesPerSec > 0 -> TransferFormatting.formatSpeedCompact(speedBytesPerSec)
            indeterminate -> if (direction == TransferDirection.UPLOAD) "发送中" else "接收中"
            etaSeconds in 1L..5999L -> "${percent}%·${etaShortText}"
            else -> "${percent}%"
        }
}

object TransferFormatting {

    fun formatBytes(bytes: Long): String {
        val v = max(0L, bytes)
        return when {
            v >= 1L shl 30 -> String.format(Locale.US, "%.2f GB", v.toDouble() / (1L shl 30))
            v >= 1L shl 20 -> String.format(Locale.US, "%.1f MB", v.toDouble() / (1L shl 20))
            v >= 1L shl 10 -> String.format(Locale.US, "%.0f KB", v.toDouble() / (1L shl 10))
            else -> "$v B"
        }
    }

    fun formatSpeed(bytesPerSec: Double): String {
        if (bytesPerSec <= 1.0) return "计算中"
        return when {
            bytesPerSec >= (1L shl 30) -> String.format(Locale.US, "%.2f GB/s", bytesPerSec / (1L shl 30))
            bytesPerSec >= (1L shl 20) -> String.format(Locale.US, "%.1f MB/s", bytesPerSec / (1L shl 20))
            bytesPerSec >= (1L shl 10) -> String.format(Locale.US, "%.0f KB/s", bytesPerSec / (1L shl 10))
            else -> "${bytesPerSec.roundToLong()} B/s"
        }
    }

    fun formatSpeedCompact(bytesPerSec: Double): String {
        if (bytesPerSec <= 1.0) return "…"
        return when {
            bytesPerSec >= (1L shl 20) -> String.format(Locale.US, "%.0fM/s", bytesPerSec / (1L shl 20))
            bytesPerSec >= (1L shl 10) -> String.format(Locale.US, "%.0fK/s", bytesPerSec / (1L shl 10))
            else -> "${bytesPerSec.roundToLong()}B/s"
        }
    }

    fun formatEta(seconds: Long): String {
        if (seconds < 0L) return "计算中"
        if (seconds == 0L) return "即将完成"
        val h = seconds / 3600L
        val m = (seconds % 3600L) / 60L
        val s = seconds % 60L
        return when {
            h > 0L -> if (m > 0L) "约 ${h} 小时 ${m} 分" else "约 ${h} 小时"
            m > 0L -> if (s > 0L) "剩余 ${m} 分 ${s} 秒" else "剩余 ${m} 分钟"
            else -> "剩余 ${s} 秒"
        }
    }

    fun formatEtaShort(seconds: Long): String {
        if (seconds <= 0L) return "<1s"
        val h = seconds / 3600L
        val m = (seconds % 3600L) / 60L
        val s = seconds % 60L
        return when {
            h > 0L -> "${h}h${m}m"
            m > 0L -> "${m}m${s}s"
            else -> "${s}s"
        }
    }

    fun formatDuration(ms: Long): String {
        val sec = max(1L, (ms + 500L) / 1000L)
        return when {
            sec >= 3600L -> "${sec / 3600L}小时${(sec % 3600L) / 60L}分"
            sec >= 60L -> "${sec / 60L}分${sec % 60L}秒"
            else -> "${sec}秒"
        }
    }
}

/**
 * 传输进度、EMA 平滑速度、ETA 剩余时间与刷新节流器。
 * 支持单文件与多文件聚合计算，纯 Kotlin 零 Android 强依赖，方便单元测试。
 */
class TransferMetricsTracker(
    private val direction: TransferDirection,
    private val peerLabel: String,
    private val fileCount: Int,
    initialTotalBytes: Long,
    nowMs: Long = System.currentTimeMillis()
) {
    private val startMs: Long = nowMs
    private var lastSampleMs: Long = nowMs
    private var lastSampleBytes: Long = 0L
    private var lastEmitMs: Long = 0L
    private var lastEmitPercent: Int = -1
    private var emaSpeed: Double = 0.0
    private var totalBytes: Long = initialTotalBytes
    private var peakTransferred: Long = 0L

    fun update(
        currentFileName: String,
        fileIndex: Int,
        transferredBytes: Long,
        knownTotalBytes: Long = totalBytes,
        nowMs: Long = System.currentTimeMillis(),
        force: Boolean = false
    ): TransferSnapshot? {
        if (knownTotalBytes > 0L) {
            totalBytes = knownTotalBytes
        }
        val clampedTransferred = max(peakTransferred, transferredBytes)
        peakTransferred = clampedTransferred

        val dtMs = nowMs - lastSampleMs
        val deltaBytes = clampedTransferred - lastSampleBytes
        if (dtMs >= 200L && deltaBytes >= 0L) {
            val instantSpeed = deltaBytes.toDouble() * 1000.0 / dtMs.toDouble()
            emaSpeed = if (emaSpeed <= 0.0) {
                instantSpeed
            } else {
                emaSpeed * 0.70 + instantSpeed * 0.30
            }
            lastSampleMs = nowMs
            lastSampleBytes = clampedTransferred
        }

        val indeterminate = totalBytes <= 0L
        val percent = if (indeterminate) {
            0
        } else {
            ((clampedTransferred * 100L) / totalBytes).toInt().coerceIn(0, 100)
        }

        val shouldEmit = force ||
            lastEmitMs == 0L ||
            (nowMs - lastEmitMs >= MIN_EMIT_INTERVAL_MS) ||
            (!indeterminate && percent != lastEmitPercent && (percent == 100 || percent - lastEmitPercent >= 2))

        if (!shouldEmit) return null

        lastEmitMs = nowMs
        lastEmitPercent = percent

        val etaSec = if (indeterminate || emaSpeed < 1.0) {
            -1L
        } else {
            val remain = max(0L, totalBytes - clampedTransferred)
            if (remain == 0L) 0L else max(1L, (remain.toDouble() / emaSpeed).roundToLong())
        }

        return TransferSnapshot(
            direction = direction,
            peerLabel = peerLabel,
            currentFileName = currentFileName,
            fileIndex = fileIndex,
            fileCount = max(1, fileCount),
            transferredBytes = clampedTransferred,
            totalBytes = totalBytes,
            percent = percent,
            indeterminate = indeterminate,
            speedBytesPerSec = emaSpeed,
            etaSeconds = etaSec,
            elapsedMs = max(0L, nowMs - startMs)
        )
    }

    fun averageSpeedBytesPerSec(finalBytes: Long, nowMs: Long = System.currentTimeMillis()): Double {
        val bytes = max(peakTransferred, finalBytes)
        val elapsedMs = max(1L, nowMs - startMs)
        return bytes.toDouble() * 1000.0 / elapsedMs.toDouble()
    }

    fun elapsedMs(nowMs: Long = System.currentTimeMillis()): Long = max(0L, nowMs - startMs)

    companion object {
        const val MIN_EMIT_INTERVAL_MS = 450L
    }
}

/**
 * ClipBridge 传输灵动岛统一主题色板（与 App 主界面蓝青紫/翡翠青液态玻璃视觉严格对齐）。
 * 纯 Kotlin 定义，供 Android 16 ProgressStyle、小米超级岛、玻璃徽章与单元测试共享。
 */
data class TransferThemePalette(
    val accentColor: Int,
    val startColor: Int,
    val midColor: Int,
    val endColor: Int,
    val trackColor: Int,
    val accentHex: String,
    val startHex: String,
    val endHex: String,
    val trackHex: String,
    val glassTintHex: String,
    val titleLightHex: String,
    val titleDarkHex: String
)

object TransferThemePalettes {
    // 上传：与 BrandLogoView & 「发剪贴板」按钮一致的蓝青紫液态极光
    val UPLOAD = TransferThemePalette(
        accentColor = 0xFF0A84FF.toInt(),
        startColor = 0xFF0EA5E9.toInt(),
        midColor = 0xFF0A84FF.toInt(),
        endColor = 0xFF5E5CE6.toInt(),
        trackColor = 0x3838BDF8,
        accentHex = "#FF0A84FF",
        startHex = "#FF0EA5E9",
        endHex = "#FF5E5CE6",
        trackHex = "#3338BDF8",
        glassTintHex = "#160A84FF",
        titleLightHex = "#FF0A66E0",
        titleDarkHex = "#FF60C8FF"
    )

    // 接收：与「发文件」按钮一致的冰青翡翠液态极光
    val DOWNLOAD = TransferThemePalette(
        accentColor = 0xFF06B6D4.toInt(),
        startColor = 0xFF06B6D4.toInt(),
        midColor = 0xFF0EA5E9.toInt(),
        endColor = 0xFF30D158.toInt(),
        trackColor = 0x3834D399,
        accentHex = "#FF06B6D4",
        startHex = "#FF06B6D4",
        endHex = "#FF30D158",
        trackHex = "#3334D399",
        glassTintHex = "#1606B6D4",
        titleLightHex = "#FF047857",
        titleDarkHex = "#FF5EEAD4"
    )

    // 完成：琉璃翠蓝极光
    val DONE = TransferThemePalette(
        accentColor = 0xFF30D158.toInt(),
        startColor = 0xFF34D399.toInt(),
        midColor = 0xFF10B981.toInt(),
        endColor = 0xFF0EA5E9.toInt(),
        trackColor = 0x3830D158,
        accentHex = "#FF30D158",
        startHex = "#FF34D399",
        endHex = "#FF0EA5E9",
        trackHex = "#3330D158",
        glassTintHex = "#1610B981",
        titleLightHex = "#FF15803D",
        titleDarkHex = "#FF6EE7B7"
    )

    fun forDirection(direction: TransferDirection, done: Boolean = false): TransferThemePalette = when {
        done -> DONE
        direction == TransferDirection.UPLOAD -> UPLOAD
        else -> DOWNLOAD
    }
}

/**
 * 全品牌原生灵动岛 / 超级岛 / 流体云 / 原子岛 / 实况窗文件传输通知适配器。
 *
 * 分层协议栈：
 * 1. Android 16+ (API 36+) 原生 Live Updates：Notification.ProgressStyle（三段极光渐进色带 + 琉璃光珠游标）
 *    + setShortCriticalText + requestPromotedOngoing + 液态玻璃圆角方标 LargeIcon；
 * 2. 小米/红米 HyperOS 2/3/4 超级岛 & 焦点通知：miui.focus.param (param_v2 + param_island + bgInfo 半透玻璃光晕 + 渐变 progressInfo)
 *    + miui.focus.pics 液态玻璃徽章；
 * 3. 华为/荣耀实况窗 (notification.live.*) & 魅族 Flyme 实况胶囊兼容扩展；
 * 4. Android 10–15 静音高信息密度液态主题色进度通知兜底。
 */
object TransferIslandNotifier {

    const val LIVE_CHANNEL_ID = "clipbridge_file_live"
    private const val EXTRA_REQUEST_PROMOTED_ONGOING = "android.requestPromotedOngoing"
    private const val PIC_KEY_UPLOAD = "miui.focus.pic_cb_glass_upload"
    private const val PIC_KEY_DOWNLOAD = "miui.focus.pic_cb_glass_download"
    private const val PIC_KEY_DONE = "miui.focus.pic_cb_glass_done"
    private const val PIC_KEY_BG_UPLOAD = "miui.focus.pic_cb_bg_upload"
    private const val PIC_KEY_BG_DOWNLOAD = "miui.focus.pic_cb_bg_download"
    private const val PIC_KEY_BG_DONE = "miui.focus.pic_cb_bg_done"

    private const val COLOR_CONTENT_LIGHT_HEX = "#CC334155"
    private const val COLOR_CONTENT_DARK_HEX = "#DCE2E8F0"

    @Volatile private var cachedUploadIcon: Icon? = null
    @Volatile private var cachedDownloadIcon: Icon? = null
    @Volatile private var cachedDoneIcon: Icon? = null
    @Volatile private var cachedUploadBg: Icon? = null
    @Volatile private var cachedDownloadBg: Icon? = null
    @Volatile private var cachedDoneBg: Icon? = null
    @Volatile private var cachedUploadTracker: Icon? = null
    @Volatile private var cachedDownloadTracker: Icon? = null

    private enum class Vendor {
        XIAOMI,
        HUAWEI_HONOR,
        MEIZU,
        OTHER
    }

    private val vendor: Vendor by lazy {
        val brand = "${Build.MANUFACTURER} ${Build.BRAND}".lowercase(Locale.US)
        when {
            brand.contains("xiaomi") || brand.contains("redmi") || brand.contains("poco") -> Vendor.XIAOMI
            brand.contains("huawei") || brand.contains("honor") -> Vendor.HUAWEI_HONOR
            brand.contains("meizu") -> Vendor.MEIZU
            else -> Vendor.OTHER
        }
    }

    fun ensureChannel(context: Context) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        if (nm.getNotificationChannel(LIVE_CHANNEL_ID) != null) return
        // Android 16 Live Updates 要求渠道重要性不得为 IMPORTANCE_MIN；
        // 使用 IMPORTANCE_DEFAULT 并显式关闭声音和震动，既可晋升灵动岛又绝不打扰用户。
        val ch = NotificationChannel(
            LIVE_CHANNEL_ID,
            "文件传输实况进度",
            NotificationManager.IMPORTANCE_DEFAULT
        ).apply {
            description = "在灵动岛与通知栏实时显示文件传输进度、速度与预计剩余时间"
            setSound(null, null)
            enableVibration(false)
            enableLights(false)
            setShowBadge(false)
            lockscreenVisibility = Notification.VISIBILITY_PUBLIC
        }
        nm.createNotificationChannel(ch)
    }

    fun canPostLiveUpdates(context: Context): Boolean {
        if (Build.VERSION.SDK_INT < 36) return true
        return runCatching {
            val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            nm.canPostPromotedNotifications()
        }.getOrDefault(false)
    }

    fun openLiveUpdateSettings(context: Context) {
        if (Build.VERSION.SDK_INT >= 36) {
            val promoIntent = Intent("android.settings.APP_NOTIFICATION_PROMOTION_SETTINGS").apply {
                putExtra(Settings.EXTRA_APP_PACKAGE, context.packageName)
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            if (runCatching { context.startActivity(promoIntent) }.isSuccess) return
        }
        val fallback = Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS).apply {
            putExtra(Settings.EXTRA_APP_PACKAGE, context.packageName)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        runCatching { context.startActivity(fallback) }
    }

    fun notifyProgress(
        context: Context,
        notifId: Int,
        snapshot: TransferSnapshot,
        isFirstUpdate: Boolean,
        contentIntent: PendingIntent? = null
    ) {
        ensureChannel(context)
        val palette = TransferThemePalettes.forDirection(snapshot.direction)
        val title = buildProgressTitle(snapshot)
        val detail = buildProgressDetail(snapshot)
        val subText = if (snapshot.indeterminate) {
            snapshot.speedText
        } else {
            "${snapshot.percent}% · ${snapshot.speedText}"
        }
        val smallIconRes = R.drawable.ic_stat_clipbridge
        val badgeIcon = getOrCreateGlassBadgeIcon(snapshot.direction, done = false)

        val notif = if (Build.VERSION.SDK_INT >= 36) {
            buildAndroid16LiveNotification(
                context = context,
                title = title,
                detail = detail,
                subText = subText,
                smallIconRes = smallIconRes,
                badgeIcon = badgeIcon,
                palette = palette,
                snapshot = snapshot,
                contentIntent = contentIntent
            )
        } else {
            Notification.Builder(context, LIVE_CHANNEL_ID)
                .setSmallIcon(smallIconRes)
                .setLargeIcon(badgeIcon)
                .setColor(palette.accentColor)
                .setContentTitle(title)
                .setContentText(detail)
                .setSubText(subText)
                .setProgress(100, snapshot.percent, snapshot.indeterminate)
                .setOngoing(true)
                .setOnlyAlertOnce(true)
                .setCategory(Notification.CATEGORY_PROGRESS)
                .setVisibility(Notification.VISIBILITY_PUBLIC)
                .apply { if (contentIntent != null) setContentIntent(contentIntent) }
                .build()
        }

        attachVendorIslandExtras(notif, snapshot, isFirstUpdate, finished = false)
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        runCatching { nm.notify(notifId, notif) }
    }

    fun notifyFinished(
        context: Context,
        notifId: Int,
        direction: TransferDirection,
        ok: Boolean,
        title: String,
        summaryText: String,
        contentIntent: PendingIntent? = null
    ) {
        ensureChannel(context)
        val palette = if (ok) TransferThemePalettes.DONE else TransferThemePalettes.UPLOAD
        val smallIconRes = if (ok) R.drawable.ic_stat_clipbridge else android.R.drawable.stat_notify_error
        val badgeIcon = if (ok) getOrCreateGlassBadgeIcon(direction, done = true) else null
        val notif = Notification.Builder(context, LIVE_CHANNEL_ID)
            .setSmallIcon(smallIconRes)
            .setColor(if (ok) palette.accentColor else 0xFFFF453A.toInt())
            .apply { if (badgeIcon != null) setLargeIcon(badgeIcon) }
            .setContentTitle(title)
            .setContentText(summaryText)
            .setOngoing(false)
            .setAutoCancel(true)
            .setOnlyAlertOnce(true)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .apply { if (contentIntent != null) setContentIntent(contentIntent) }
            .build()

        // 显式关闭华为/荣耀实况窗等需要结束事件机的通道，避免胶囊残留。
        if (vendor == Vendor.HUAWEI_HONOR) {
            notif.extras.putInt("notification.live.operation", 2)
            notif.extras.putInt("notification.live.type", 3)
            notif.extras.putCharSequence("notification.live.titleOverlay", title)
        } else if (vendor == Vendor.XIAOMI && ok) {
            notif.extras.putString(
                "miui.focus.param",
                buildXiaomiFinishedJson(title = title, summary = summaryText)
            )
            notif.extras.putString("miui.focus.ticker", title)
            val pics = Bundle().apply {
                putParcelable(PIC_KEY_DONE, getOrCreateGlassBadgeIcon(direction, done = true))
                putParcelable(PIC_KEY_BG_DONE, getOrCreateGlassBackdrop(direction, done = true))
            }
            notif.extras.putBundle("miui.focus.pics", pics)
        }

        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        runCatching { nm.notify(notifId, notif) }
    }

    private fun buildAndroid16LiveNotification(
        context: Context,
        title: String,
        detail: String,
        subText: String,
        smallIconRes: Int,
        badgeIcon: Icon,
        palette: TransferThemePalette,
        snapshot: TransferSnapshot,
        contentIntent: PendingIntent?
    ): Notification {
        val builder = Notification.Builder(context, LIVE_CHANNEL_ID)
            .setSmallIcon(smallIconRes)
            .setLargeIcon(badgeIcon)
            .setColor(palette.accentColor)
            .setContentTitle(title)
            .setContentText(detail)
            .setSubText(subText)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setCategory(Notification.CATEGORY_PROGRESS)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .setShowWhen(true)

        if (contentIntent != null) {
            builder.setContentIntent(contentIntent)
        }

        if (Build.VERSION.SDK_INT >= 36) {
            // 三段极光渐进色带 + 琉璃光珠游标，契合 ClipBridge 液态玻璃主题色
            val style = Notification.ProgressStyle()
                .setProgressIndeterminate(snapshot.indeterminate)
                .setStyledByProgress(true)
                .addProgressSegment(Notification.ProgressStyle.Segment(34).setColor(palette.startColor))
                .addProgressSegment(Notification.ProgressStyle.Segment(33).setColor(palette.midColor))
                .addProgressSegment(Notification.ProgressStyle.Segment(33).setColor(palette.endColor))
                .setProgressTrackerIcon(getOrCreateTrackerIcon(snapshot.direction))
            if (!snapshot.indeterminate) {
                style.setProgress(snapshot.percent)
            }
            builder.setStyle(style)
            builder.setShortCriticalText(snapshot.chipText)
            if (snapshot.etaSeconds > 0L) {
                builder.setWhen(System.currentTimeMillis() + snapshot.etaSeconds * 1000L)
            }
        }

        val extras = Bundle().apply {
            putBoolean(EXTRA_REQUEST_PROMOTED_ONGOING, true)
        }
        builder.addExtras(extras)
        return builder.build()
    }

    private fun attachVendorIslandExtras(
        notif: Notification,
        snapshot: TransferSnapshot,
        isFirstUpdate: Boolean,
        finished: Boolean
    ) {
        when (vendor) {
            Vendor.XIAOMI -> {
                val picKey = if (snapshot.direction == TransferDirection.UPLOAD) PIC_KEY_UPLOAD else PIC_KEY_DOWNLOAD
                val bgPicKey = if (snapshot.direction == TransferDirection.UPLOAD) PIC_KEY_BG_UPLOAD else PIC_KEY_BG_DOWNLOAD
                notif.extras.putString("miui.focus.param", buildXiaomiFocusJson(snapshot, picKey, bgPicKey))
                notif.extras.putString("miui.focus.ticker", "${snapshot.chipText} · ${snapshot.speedText}")
                val pics = Bundle().apply {
                    putParcelable(picKey, getOrCreateGlassBadgeIcon(snapshot.direction, done = finished))
                    putParcelable(bgPicKey, getOrCreateGlassBackdrop(snapshot.direction, done = finished))
                }
                notif.extras.putBundle("miui.focus.pics", pics)
            }
            Vendor.HUAWEI_HONOR -> {
                notif.extras.putInt("notification.live.operation", if (finished) 2 else if (isFirstUpdate) 0 else 1)
                notif.extras.putString("notification.live.event", "FILE_TRANSFER")
                notif.extras.putInt("notification.live.type", 3)
                notif.extras.putCharSequence(
                    "notification.live.titleOverlay",
                    "${snapshot.chipText} · ${snapshot.speedText}"
                )
            }
            Vendor.MEIZU -> {
                notif.extras.putBoolean("is_live", !finished)
                notif.extras.putString("live_capsule_text", snapshot.chipText)
            }
            Vendor.OTHER -> Unit
        }
    }

    /**
     * 生成小米 HyperOS 2/3/4 超级岛 + 焦点通知 param_v2 协议 JSON（液态玻璃半透光晕 + 极光双色渐变进度）。
     */
    internal fun buildXiaomiFocusJson(
        snapshot: TransferSnapshot,
        picKey: String = if (snapshot.direction == TransferDirection.UPLOAD) PIC_KEY_UPLOAD else PIC_KEY_DOWNLOAD,
        bgPicKey: String = if (snapshot.direction == TransferDirection.UPLOAD) PIC_KEY_BG_UPLOAD else PIC_KEY_BG_DOWNLOAD
    ): String {
        val palette = TransferThemePalettes.forDirection(snapshot.direction)
        val actionLabel = if (snapshot.direction == TransferDirection.UPLOAD) {
            "发送到 ${snapshot.peerLabel}"
        } else {
            "接收自 ${snapshot.peerLabel}"
        }
        val shortName = ellipsizeFileName(snapshot.currentFileName, 18)
        val stepSuffix = if (snapshot.fileCount > 1) " (${snapshot.fileIndex}/${snapshot.fileCount})" else ""

        val progressInfoObj = JSONObject().apply {
            put("progress", snapshot.percent)
            put("colorReach", palette.accentHex)
            put("colorUnReach", palette.trackHex)
        }

        val bigIslandArea = JSONObject().apply {
            put(
                "imageTextInfoLeft",
                JSONObject().apply {
                    put("type", 1)
                    put(
                        "picInfo",
                        JSONObject().apply {
                            put("type", 1)
                            put("pic", picKey)
                        }
                    )
                    put(
                        "textInfo",
                        JSONObject().apply {
                            put("title", "$actionLabel$stepSuffix")
                            put("content", shortName)
                            put("showHighlightColor", true)
                        }
                    )
                }
            )
            put(
                "progressTextInfo",
                JSONObject().apply {
                    put("progressInfo", progressInfoObj)
                    put(
                        "textInfo",
                        JSONObject().apply {
                            put("frontTitle", snapshot.etaText)
                            put("title", if (snapshot.indeterminate) snapshot.speedText else "${snapshot.percent}%")
                            put("content", "${snapshot.speedText} · ${snapshot.sizeProgressText}")
                        }
                    )
                }
            )
        }

        val smallIslandArea = JSONObject().apply {
            put(
                "picInfo",
                JSONObject().apply {
                    put("type", 1)
                    put("pic", picKey)
                }
            )
            put(
                "textInfo",
                JSONObject().apply {
                    put("title", snapshot.chipText)
                }
            )
        }

        val paramIsland = JSONObject().apply {
            put("islandProperty", 1)
            put("highlightColor", palette.accentHex)
            put("bigIslandArea", bigIslandArea)
            put("smallIslandArea", smallIslandArea)
        }

        val baseInfo = JSONObject().apply {
            put("type", 2)
            put("title", "$actionLabel$stepSuffix · ${snapshot.percent}%")
            put("content", "$shortName · ${snapshot.speedText} · ${snapshot.etaText}")
            put("colorTitle", palette.titleLightHex)
            put("colorTitleDark", palette.titleDarkHex)
            put("colorContent", COLOR_CONTENT_LIGHT_HEX)
            put("colorContentDark", COLOR_CONTENT_DARK_HEX)
            put(
                "picInfo",
                JSONObject().apply {
                    put("type", 1)
                    put("pic", picKey)
                }
            )
        }

        // 半透液态玻璃极光叠加背景（保留系统实时高斯模糊，仅镀上极光柔光与玻璃亮边）
        val bgInfo = JSONObject().apply {
            put("type", 1)
            put("picBg", bgPicKey)
            put("colorBg", palette.glassTintHex)
        }

        // 真正双色极光渐变进度条（上传 冰青→星云紫，接收 冷青→翡翠绿）
        val rootProgress = JSONObject().apply {
            put("progress", snapshot.percent)
            put("colorProgress", palette.startHex)
            put("colorProgressEnd", palette.endHex)
            put("colorUnReach", palette.trackHex)
        }

        val paramV2 = JSONObject().apply {
            put("protocol", 3)
            put("business", "clipbridge_transfer")
            put("updatable", true)
            put("enableFloat", false)
            put("ticker", "${snapshot.chipText} ${snapshot.speedText}")
            put("param_island", paramIsland)
            put("baseInfo", baseInfo)
            put("bgInfo", bgInfo)
            put("progressInfo", rootProgress)
        }

        return JSONObject().put("param_v2", paramV2).toString()
    }

    internal fun buildXiaomiFinishedJson(title: String, summary: String): String {
        val palette = TransferThemePalettes.DONE
        val baseInfo = JSONObject().apply {
            put("type", 2)
            put("title", title)
            put("content", summary)
            put("colorTitle", palette.titleLightHex)
            put("colorTitleDark", palette.titleDarkHex)
            put("colorContent", COLOR_CONTENT_LIGHT_HEX)
            put("colorContentDark", COLOR_CONTENT_DARK_HEX)
            put(
                "picInfo",
                JSONObject().apply {
                    put("type", 1)
                    put("pic", PIC_KEY_DONE)
                }
            )
        }
        val bgInfo = JSONObject().apply {
            put("type", 1)
            put("picBg", PIC_KEY_BG_DONE)
            put("colorBg", palette.glassTintHex)
        }
        val smallIslandArea = JSONObject().apply {
            put(
                "picInfo",
                JSONObject().apply {
                    put("type", 1)
                    put("pic", PIC_KEY_DONE)
                }
            )
            put("textInfo", JSONObject().apply { put("title", "已完成") })
        }
        val paramIsland = JSONObject().apply {
            put("islandProperty", 1)
            put("highlightColor", palette.accentHex)
            put("smallIslandArea", smallIslandArea)
        }
        val paramV2 = JSONObject().apply {
            put("protocol", 3)
            put("business", "clipbridge_transfer")
            put("updatable", true)
            put("enableFloat", false)
            put("ticker", title)
            put("param_island", paramIsland)
            put("baseInfo", baseInfo)
            put("bgInfo", bgInfo)
        }
        return JSONObject().put("param_v2", paramV2).toString()
    }

    private fun buildProgressTitle(snapshot: TransferSnapshot): String {
        val step = if (snapshot.fileCount > 1) " (${snapshot.fileIndex}/${snapshot.fileCount})" else ""
        return if (snapshot.direction == TransferDirection.UPLOAD) {
            "正在发送到 ${snapshot.peerLabel}$step"
        } else {
            "正在接收来自 ${snapshot.peerLabel}$step"
        }
    }

    private fun buildProgressDetail(snapshot: TransferSnapshot): String {
        val name = ellipsizeFileName(snapshot.currentFileName, 22)
        val parts = ArrayList<String>(4)
        parts.add(name)
        if (!snapshot.indeterminate) {
            parts.add("${snapshot.percent}%")
        }
        if (snapshot.speedBytesPerSec > 1.0) {
            parts.add(snapshot.speedText)
        }
        if (snapshot.etaSeconds >= 0L) {
            parts.add(snapshot.etaText)
        } else if (snapshot.transferredBytes > 0L) {
            parts.add(snapshot.sizeProgressText)
        }
        return parts.joinToString(" · ")
    }

    private fun ellipsizeFileName(name: String, maxLen: Int): String {
        if (name.length <= maxLen) return name
        val dot = name.lastIndexOf('.')
        if (dot in 1 until name.length - 1 && name.length - dot <= 6) {
            val ext = name.substring(dot)
            val headLen = max(4, maxLen - ext.length - 1)
            return name.take(headLen) + "…" + ext
        }
        return name.take(maxLen - 1) + "…"
    }

    private fun getOrCreateGlassBadgeIcon(direction: TransferDirection, done: Boolean): Icon {
        if (done) {
            cachedDoneIcon?.let { return it }
            val created = renderGlassIslandBadge(TransferThemePalettes.DONE, kind = 2)
            cachedDoneIcon = created
            return created
        }
        return if (direction == TransferDirection.UPLOAD) {
            cachedUploadIcon?.let { return it }
            val created = renderGlassIslandBadge(TransferThemePalettes.UPLOAD, kind = 0)
            cachedUploadIcon = created
            created
        } else {
            cachedDownloadIcon?.let { return it }
            val created = renderGlassIslandBadge(TransferThemePalettes.DOWNLOAD, kind = 1)
            cachedDownloadIcon = created
            created
        }
    }

    private fun getOrCreateGlassBackdrop(direction: TransferDirection, done: Boolean): Icon {
        if (done) {
            cachedDoneBg?.let { return it }
            val created = renderGlassCardBackdrop(TransferThemePalettes.DONE)
            cachedDoneBg = created
            return created
        }
        return if (direction == TransferDirection.UPLOAD) {
            cachedUploadBg?.let { return it }
            val created = renderGlassCardBackdrop(TransferThemePalettes.UPLOAD)
            cachedUploadBg = created
            created
        } else {
            cachedDownloadBg?.let { return it }
            val created = renderGlassCardBackdrop(TransferThemePalettes.DOWNLOAD)
            cachedDownloadBg = created
            created
        }
    }

    private fun getOrCreateTrackerIcon(direction: TransferDirection): Icon {
        return if (direction == TransferDirection.UPLOAD) {
            cachedUploadTracker?.let { return it }
            val created = renderGlassTrackerOrb(TransferThemePalettes.UPLOAD)
            cachedUploadTracker = created
            created
        } else {
            cachedDownloadTracker?.let { return it }
            val created = renderGlassTrackerOrb(TransferThemePalettes.DOWNLOAD)
            cachedDownloadTracker = created
            created
        }
    }

    /**
     * 绘制 96x96 ClipBridge 液态玻璃圆角方标（与桌面图标及 BrandLogoView 统一视觉语言）。
     * kind: 0=上传, 1=下载, 2=完成
     */
    private fun renderGlassIslandBadge(palette: TransferThemePalette, kind: Int): Icon {
        val size = 96
        val bmp = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888)
        val c = Canvas(bmp)
        val w = size.toFloat()
        val r = w * 0.28f
        val inset = 2f
        val rect = RectF(inset, inset, w - inset, w - inset)

        // 1. 软件主题三段极光渐变底面
        val bgPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                0f, 0f, w, w,
                intArrayOf(palette.startColor, palette.midColor, palette.endColor),
                floatArrayOf(0f, 0.52f, 1f),
                Shader.TileMode.CLAMP
            )
        }
        c.drawRoundRect(rect, r, r, bgPaint)

        // 2. 顶部液态玻璃弧面高光反射
        val glossRect = RectF(w * 0.08f, w * 0.06f, w * 0.92f, w * 0.52f)
        val glossPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                0f, glossRect.top, 0f, glossRect.bottom,
                Color.argb(122, 255, 255, 255),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        c.drawRoundRect(glossRect, r * 0.72f, r * 0.72f, glossPaint)

        // 3. 底部环境微光折射
        val bottomGlowPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = RadialGradient(
                w * 0.5f, w * 0.92f, w * 0.55f,
                Color.argb(64, 255, 255, 255),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        c.drawRoundRect(rect, r, r, bottomGlowPaint)

        // 4. 液态玻璃折射亮边（左上高光 → 右下柔光）
        val rimPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = 2.2f
            shader = LinearGradient(
                0f, 0f, w, w,
                intArrayOf(Color.argb(190, 255, 255, 255), Color.argb(60, 255, 255, 255), Color.argb(125, 255, 255, 255)),
                floatArrayOf(0f, 0.55f, 1f),
                Shader.TileMode.CLAMP
            )
        }
        c.drawRoundRect(rect, r, r, rimPaint)

        // 5. 极淡冷阴影 + 居中白色符号（清晰传输方向 + 极简桥弧呼应）
        val glyphPath = Path()
        val arcPath = Path()
        when (kind) {
            0 -> {
                // 上传箭头 + 下方互传桥底弧
                glyphPath.moveTo(48f, 62f)
                glyphPath.lineTo(48f, 27f)
                glyphPath.moveTo(33f, 41f)
                glyphPath.lineTo(48f, 26f)
                glyphPath.lineTo(63f, 41f)
                arcPath.moveTo(27f, 68f)
                arcPath.quadTo(48f, 77f, 69f, 68f)
            }
            1 -> {
                // 下载箭头 + 上方互传桥顶弧
                glyphPath.moveTo(48f, 34f)
                glyphPath.lineTo(48f, 69f)
                glyphPath.moveTo(33f, 55f)
                glyphPath.lineTo(48f, 70f)
                glyphPath.lineTo(63f, 55f)
                arcPath.moveTo(27f, 28f)
                arcPath.quadTo(48f, 19f, 69f, 28f)
            }
            else -> {
                // 完成优雅勾选
                glyphPath.moveTo(28f, 49f)
                glyphPath.lineTo(42f, 63f)
                glyphPath.lineTo(69f, 34f)
            }
        }

        val shadowPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.argb(56, 8, 25, 58)
            style = Paint.Style.STROKE
            strokeWidth = 8.4f
            strokeCap = Paint.Cap.ROUND
            strokeJoin = Paint.Join.ROUND
        }
        val strokePaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.WHITE
            style = Paint.Style.STROKE
            strokeWidth = 7.4f
            strokeCap = Paint.Cap.ROUND
            strokeJoin = Paint.Join.ROUND
        }
        c.save()
        c.translate(0f, 1.8f)
        c.drawPath(glyphPath, shadowPaint)
        c.restore()
        c.drawPath(glyphPath, strokePaint)

        if (!arcPath.isEmpty) {
            val bridgeArcPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
                color = Color.argb(185, 255, 255, 255)
                style = Paint.Style.STROKE
                strokeWidth = 4.6f
                strokeCap = Paint.Cap.ROUND
            }
            c.drawPath(arcPath, bridgeArcPaint)
        }

        return Icon.createWithBitmap(bmp)
    }

    /**
     * 绘制 420x148 半透液态玻璃极光氛围贴图，供小米超级岛/焦点卡片 bgInfo 叠加在系统实时模糊之上。
     * 严格控制透明度，保留系统原生毛玻璃通透感，叠加 ClipBridge 主题双角极光与顶部玻璃折射高光边。
     */
    private fun renderGlassCardBackdrop(palette: TransferThemePalette): Icon {
        val w = 420
        val h = 148
        val bmp = Bitmap.createBitmap(w, h, Bitmap.Config.ARGB_8888)
        val c = Canvas(bmp)
        val wf = w.toFloat()
        val hf = h.toFloat()

        // 1. 极轻薄的主题液态玻璃雾层（高通透，不遮盖底层实时模糊）
        val tintPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                0f, 0f, wf, hf,
                intArrayOf(
                    withAlpha(palette.startColor, 34),
                    withAlpha(palette.midColor, 20),
                    withAlpha(palette.endColor, 32)
                ),
                floatArrayOf(0f, 0.5f, 1f),
                Shader.TileMode.CLAMP
            )
        }
        c.drawRect(0f, 0f, wf, hf, tintPaint)

        // 2. 左上角极光柔光团（呼应 App 内 AmbientBackdropDrawable）
        val leftOrb = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = RadialGradient(
                wf * 0.14f, hf * 0.12f, wf * 0.44f,
                withAlpha(palette.startColor, 78),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        c.drawRect(0f, 0f, wf, hf, leftOrb)

        // 3. 右下角极光柔光团
        val rightOrb = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = RadialGradient(
                wf * 0.88f, hf * 0.90f, wf * 0.40f,
                withAlpha(palette.endColor, 68),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        c.drawRect(0f, 0f, wf, hf, rightOrb)

        // 4. 顶部液态玻璃镜面弧光扫掠
        val specularPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                0f, 0f, 0f, hf * 0.42f,
                Color.argb(58, 255, 255, 255),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        c.drawRect(0f, 0f, wf, hf * 0.42f, specularPaint)

        // 5. 顶部 2px 玻璃边缘折射亮线
        val edgePaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                0f, 0f, wf, 0f,
                intArrayOf(Color.argb(24, 255, 255, 255), Color.argb(128, 255, 255, 255), Color.argb(30, 255, 255, 255)),
                floatArrayOf(0f, 0.45f, 1f),
                Shader.TileMode.CLAMP
            )
        }
        c.drawRect(0f, 0f, wf, 2.5f, edgePaint)

        return Icon.createWithBitmap(bmp)
    }

    /**
     * 绘制 36x36 Android 16 ProgressStyle 琉璃光珠游标，随传输进度在极光色带上滑动。
     */
    private fun renderGlassTrackerOrb(palette: TransferThemePalette): Icon {
        val size = 36
        val bmp = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888)
        val c = Canvas(bmp)
        val cx = size / 2f
        val cy = size / 2f

        // 外圈极光光晕
        val halo = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = RadialGradient(
                cx, cy, cx,
                withAlpha(palette.accentColor, 180),
                Color.TRANSPARENT,
                Shader.TileMode.CLAMP
            )
        }
        c.drawCircle(cx, cy, cx, halo)

        // 琉璃珠本体
        val body = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            shader = LinearGradient(
                cx - 9f, cy - 9f, cx + 9f, cy + 9f,
                intArrayOf(Color.WHITE, palette.startColor, palette.endColor),
                floatArrayOf(0f, 0.45f, 1f),
                Shader.TileMode.CLAMP
            )
        }
        c.drawCircle(cx, cy, 9.5f, body)

        // 珠面高光点与白边
        val ring = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.argb(230, 255, 255, 255)
            style = Paint.Style.STROKE
            strokeWidth = 2f
        }
        c.drawCircle(cx, cy, 9.5f, ring)

        val glint = Paint(Paint.ANTI_ALIAS_FLAG).apply { color = Color.WHITE }
        c.drawCircle(cx - 2.6f, cy - 2.6f, 2.4f, glint)

        return Icon.createWithBitmap(bmp)
    }

    private fun withAlpha(color: Int, alpha: Int): Int {
        return Color.argb(alpha.coerceIn(0, 255), Color.red(color), Color.green(color), Color.blue(color))
    }
}
