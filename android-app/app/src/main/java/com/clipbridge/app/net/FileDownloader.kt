package com.clipbridge.app.net

import android.content.ContentValues
import android.content.Context
import android.net.Uri
import android.os.Build
import android.os.Environment
import android.provider.MediaStore
import com.clipbridge.app.data.CryptoUtil
import okhttp3.Request
import java.io.File
import java.io.FileOutputStream
import java.security.MessageDigest

data class DownloadResult(
    val ok: Boolean,
    val fileName: String,
    val savedUri: Uri? = null,
    val error: String = ""
)

object FileDownloader {

    private const val BUF_SIZE = 64 * 1024

    fun sanitizeFileName(raw: String): String {
        val base = raw.replace('\\', '/').substringAfterLast('/').trim()
        val sb = StringBuilder()
        for (ch in base) {
            if (ch.code < 0x20 || ch.code == 0x7f) continue
            when (ch) {
                '<', '>', ':', '"', '/', '\\', '|', '?', '*' -> sb.append('_')
                else -> sb.append(ch)
            }
        }
        val clean = sb.toString().trim(' ', '.')
        return if (clean.isEmpty() || clean == "." || clean == "..") {
            "clipbridge_${System.currentTimeMillis()}.bin"
        } else {
            clean.take(150)
        }
    }

    fun downloadToDownloads(
        context: Context,
        ip: String,
        port: Int,
        certFp: String,
        deviceId: String,
        sharedKey: String,
        transferId: String,
        rawFileName: String,
        expectedSha256: String,
        onProgress: (downloaded: Long, total: Long) -> Unit = { _, _ -> }
    ): DownloadResult {
        val safeName = sanitizeFileName(rawFileName)
        val ts = System.currentTimeMillis() / 1000
        val nonce = CryptoUtil.randomNonceHex(8)
        val sig = CryptoUtil.hmacSha256Hex(sharedKey, "$deviceId:$ts:$nonce")

        val client = buildPinnedClient(certFp, forWebSocket = false, forUpload = true)
        return try {
            val url = "https://$ip:$port/api/file/download?id=${Uri.encode(transferId)}"
            val req = Request.Builder()
                .url(url)
                .get()
                .header("X-Device-Id", deviceId)
                .header("X-Timestamp", ts.toString())
                .header("X-Nonce", nonce)
                .header("X-Signature", sig)
                .build()

            client.newCall(req).execute().use { resp ->
                if (!resp.isSuccessful) {
                    return DownloadResult(false, safeName, error = "HTTP ${resp.code}")
                }
                val body = resp.body ?: return DownloadResult(false, safeName, error = "响应为空")
                val total = body.contentLength()
                val md = MessageDigest.getInstance("SHA-256")

                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                    val resolver = context.contentResolver
                    val values = ContentValues().apply {
                        put(MediaStore.Downloads.DISPLAY_NAME, safeName)
                        put(MediaStore.Downloads.MIME_TYPE, "application/octet-stream")
                        put(MediaStore.Downloads.RELATIVE_PATH, "${Environment.DIRECTORY_DOWNLOADS}/ClipBridge")
                        put(MediaStore.Downloads.IS_PENDING, 1)
                    }
                    val uri = resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, values)
                        ?: return DownloadResult(false, safeName, error = "无法创建下载文件")
                    try {
                        resolver.openOutputStream(uri)?.use { out ->
                            body.byteStream().use { input ->
                                val buf = ByteArray(BUF_SIZE)
                                var written = 0L
                                var lastCb = 0L
                                while (true) {
                                    val n = input.read(buf)
                                    if (n <= 0) break
                                    out.write(buf, 0, n)
                                    md.update(buf, 0, n)
                                    written += n
                                    val now = System.currentTimeMillis()
                                    if (now - lastCb >= 250L) {
                                        lastCb = now
                                        onProgress(written, total)
                                    }
                                }
                                onProgress(written, total)
                            }
                        } ?: return DownloadResult(false, safeName, error = "无法写入下载文件")

                        val actualSha = md.digest().joinToString("") { "%02x".format(it) }
                        if (expectedSha256.isNotEmpty() && !actualSha.equals(expectedSha256, ignoreCase = true)) {
                            resolver.delete(uri, null, null)
                            return DownloadResult(false, safeName, error = "文件校验失败")
                        }

                        val done = ContentValues().apply { put(MediaStore.Downloads.IS_PENDING, 0) }
                        resolver.update(uri, done, null, null)
                        DownloadResult(true, safeName, savedUri = uri)
                    } catch (e: Throwable) {
                        runCatching { resolver.delete(uri, null, null) }
                        DownloadResult(false, safeName, error = e.message ?: "下载失败")
                    }
                } else {
                    val dir = File(
                        Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_DOWNLOADS),
                        "ClipBridge"
                    )
                    dir.mkdirs()
                    val dest = File(dir, safeName)
                    FileOutputStream(dest).use { out ->
                        body.byteStream().use { input ->
                            val buf = ByteArray(BUF_SIZE)
                            var written = 0L
                            while (true) {
                                val n = input.read(buf)
                                if (n <= 0) break
                                out.write(buf, 0, n)
                                md.update(buf, 0, n)
                                written += n
                                onProgress(written, total)
                            }
                        }
                    }
                    DownloadResult(true, safeName, savedUri = Uri.fromFile(dest))
                }
            }
        } catch (e: Throwable) {
            DownloadResult(false, safeName, error = e.message ?: "网络异常")
        } finally {
            runCatching { client.connectionPool.evictAll() }
            runCatching { client.dispatcher.executorService.shutdown() }
        }
    }
}
