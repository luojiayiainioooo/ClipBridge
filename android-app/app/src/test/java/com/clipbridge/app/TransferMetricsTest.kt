package com.clipbridge.app

import com.clipbridge.app.service.TransferDirection
import com.clipbridge.app.service.TransferFormatting
import com.clipbridge.app.service.TransferMetricsTracker
import com.clipbridge.app.service.TransferThemePalettes
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class TransferMetricsTest {

    @Test
    fun speedEmaAndEtaRemainSmoothAndAccurate() {
        val total = 100L * 1024L * 1024L // 100 MB
        val tracker = TransferMetricsTracker(
            direction = TransferDirection.UPLOAD,
            peerLabel = "Windows",
            fileCount = 1,
            initialTotalBytes = total,
            nowMs = 1_000L
        )

        val first = tracker.update("demo.mp4", 1, 0L, total, nowMs = 1_000L, force = true)
        assertNotNull(first)
        assertEquals(0, first!!.percent)
        assertEquals("0%", first.chipText)

        // 100ms 内的细碎回调且进度不足 2% 时应被节流
        val throttled = tracker.update("demo.mp4", 1, 512L * 1024L, total, nowMs = 1_100L)
        assertNull(throttled)

        // 1 秒后传了 20 MB -> 20 MB/s，剩余 80 MB -> ETA 约 4 秒
        val mid = tracker.update("demo.mp4", 1, 20L * 1024L * 1024L, total, nowMs = 2_000L)
        assertNotNull(mid)
        assertEquals(20, mid!!.percent)
        assertEquals("20.0 MB/s", mid.speedText)
        assertEquals(4L, mid.etaSeconds)
        assertEquals("剩余 4 秒", mid.etaText)
        assertEquals("20%·4s", mid.chipText)

        // 再过 1 秒传到 50 MB -> 瞬时 30 MB/s，EMA = 20*0.7 + 30*0.3 = 23 MB/s
        val next = tracker.update("demo.mp4", 1, 50L * 1024L * 1024L, total, nowMs = 3_000L)
        assertNotNull(next)
        assertEquals(50, next!!.percent)
        assertTrue(next.speedBytesPerSec in (22.5 * 1024 * 1024)..(23.5 * 1024 * 1024))
        assertEquals("50%·2s", next.chipText)

        // 完成态 100% 必须立即放行（不受节流阻塞）
        val done = tracker.update("demo.mp4", 1, total, total, nowMs = 3_100L)
        assertNotNull(done)
        assertEquals(100, done!!.percent)
        assertEquals(0L, done.etaSeconds)
        assertEquals("即将完成", done.etaText)
    }

    @Test
    fun formattingCoversBytesSpeedAndEtaRanges() {
        assertEquals("512 B", TransferFormatting.formatBytes(512))
        assertEquals("256 KB", TransferFormatting.formatBytes(256L * 1024))
        assertEquals("12.5 MB", TransferFormatting.formatBytes((12.5 * 1024 * 1024).toLong()))
        assertEquals("1.50 GB", TransferFormatting.formatBytes((1.5 * 1024 * 1024 * 1024).toLong()))

        assertEquals("剩余 45 秒", TransferFormatting.formatEta(45))
        assertEquals("剩余 2 分 5 秒", TransferFormatting.formatEta(125))
        assertEquals("约 1 小时 10 分", TransferFormatting.formatEta(4200))

        assertEquals("45s", TransferFormatting.formatEtaShort(45))
        assertEquals("2m5s", TransferFormatting.formatEtaShort(125))
        assertEquals("1h10m", TransferFormatting.formatEtaShort(4200))
    }

    @Test
    fun islandThemePalettesMatchAppLiquidGlassColors() {
        val upload = TransferThemePalettes.forDirection(TransferDirection.UPLOAD)
        assertEquals("#FF0EA5E9", upload.startHex)
        assertEquals("#FF5E5CE6", upload.endHex)
        assertNotEquals(upload.startHex, upload.endHex)
        assertTrue(upload.glassTintHex.startsWith("#16"))

        val download = TransferThemePalettes.forDirection(TransferDirection.DOWNLOAD)
        assertEquals("#FF06B6D4", download.startHex)
        assertEquals("#FF30D158", download.endHex)
        assertNotEquals(download.startHex, download.endHex)
        assertTrue(download.glassTintHex.startsWith("#16"))

        val done = TransferThemePalettes.forDirection(TransferDirection.UPLOAD, done = true)
        assertEquals("#FF30D158", done.accentHex)
    }
}
