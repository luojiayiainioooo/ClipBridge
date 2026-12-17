package com.clipbridge.app.net

import android.content.Context
import android.net.Uri
import android.os.ParcelFileDescriptor
import android.provider.OpenableColumns
import com.clipbridge.app.data.AppPrefs
import com.clipbridge.app.data.CryptoUtil
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import okhttp3.MediaType
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody
import okio.BufferedSink
import org.json.JSONObject
import java.io.FileInputStream
import java.io.IOException
import java.net.URLEncoder

data class UploadResult(
    val savedName: String,
    val size: Long
)

data class PendingUpload(
    val fileName: String,
    val totalSize: Long,
    val pfd: ParcelFileDescriptor
)

object FileUploader {

    private val OCTET_STREAM = "application/octet-stream".toMediaType()
    private const val MAX_UPLOAD_BYTES: Long = 4L * 1024L * 1024L * 1024L

    fun isAllowedShareUri(context: Context, uri: Uri): Boolean {
        if (!uri.scheme.equals("content", ignoreCase = true)) return false
        val authority = uri.authority?.lowercase() ?: return false
        val ownPkg = context.packageName.lowercase()
        if (authority == ownPkg || authority.startsWith("$ownPkg.")) return false
        return true
    }

    fun prepareUpload(context: Context, uri: Uri): PendingUpload? {
        if (!isAllowedShareUri(context, uri)) return null
        val (fileName, totalSize) = queryMeta(context, uri)
        if (totalSize > MAX_UPLOAD_BYTES) return null
        val pfd = runCatching { context.contentResolver.openFileDescriptor(uri, "r") }.getOrNull()
            ?: return null
        return PendingUpload(fileName = fileName, totalSize = totalSize, pfd = pfd)
    }

    suspend fun uploadPending(
        context: Context,
        prefs: AppPrefs,
        pending: PendingUpload,
        onProgress: (sentBytes: Long, totalBytes: Long) -> Unit = { _, _ -> }
    ): Result<UploadResult> = withContext(Dispatchers.IO) {
        try {
            runCatching {
                if (!prefs.isPaired) {
                    throw IOException("尚未配对电脑，请先打开 ClipBridge 完成配对")
                }
                if (pending.totalSize > MAX_UPLOAD_BYTES) {
                    throw IOException("文件超过 4GB 上限")
                }
                val ipAndPort = resolveTarget(context, prefs)
                try {
                    doUploadFd(prefs, ipAndPort.first, ipAndPort.second, pending, onProgress)
                } catch (firstErr: IOException) {
                    val found = LanDiscoverer(context).discover(CryptoUtil.deviceIdHash16(prefs.deviceId), 2200L)
                        ?: throw firstErr
                    if (!found.certFp.equals(prefs.pcCertFp, ignoreCase = true)) {
                        throw firstErr
                    }
                    prefs.lastPcIp = found.ip
                    prefs.lastPcPort = found.port
                    // Rewind fd if seekable before retry
                    runCatching {
                        FileInputStream(pending.pfd.fileDescriptor).channel.position(0L)
                    }
                    doUploadFd(prefs, found.ip, found.port, pending, onProgress)
                }
            }
        } finally {
            runCatching { pending.pfd.close() }
        }
    }

    private fun doUploadFd(
        prefs: AppPrefs,
        ip: String,
        port: Int,
        pending: PendingUpload,
        onProgress: (Long, Long) -> Unit
    ): UploadResult {
        val client = buildPinnedClient(prefs.pcCertFp, forWebSocket = false, forUpload = true)
        return try {
            val deviceId = prefs.deviceId
            val ts = System.currentTimeMillis() / 1000
            val nonce = CryptoUtil.randomNonceHex(8)
            val sig = CryptoUtil.hmacSha256Hex(prefs.sharedKey, "$deviceId:$ts:$nonce")
            val encodedName = URLEncoder.encode(pending.fileName, "UTF-8").replace("+", "%20")

            val body = object : RequestBody() {
                override fun contentType(): MediaType = OCTET_STREAM
                override fun contentLength(): Long = -1L
                override fun writeTo(sink: BufferedSink) {
                    val stream = FileInputStream(pending.pfd.fileDescriptor)
                    val buf = ByteArray(64 * 1024)
                    var sent = 0L
                    var lastNotify = 0L
                    while (true) {
                        val read = stream.read(buf)
                        if (read <= 0) break
                        sent += read
                        if (sent > MAX_UPLOAD_BYTES) {
                            throw IOException("文件超过 4GB 上限")
                        }
                        sink.write(buf, 0, read)
                        val now = System.currentTimeMillis()
                        if (now - lastNotify >= 150L || (pending.totalSize > 0 && sent >= pending.totalSize)) {
                            lastNotify = now
                            onProgress(sent, pending.totalSize)
                        }
                    }
                    sink.flush()
                }
            }

            val req = Request.Builder()
                .url("https://$ip:$port/api/file/upload")
                .header("X-Device-Id", deviceId)
                .header("X-Timestamp", ts.toString())
                .header("X-Nonce", nonce)
                .header("X-Signature", sig)
                .header("X-File-Name", encodedName)
                .post(body)
                .build()

            client.newCall(req).execute().use { resp ->
                val respText = resp.body?.string().orEmpty()
                if (!resp.isSuccessful) {
                    throw IOException("上传失败 HTTP ${resp.code}: $respText")
                }
                val obj = JSONObject(respText)
                UploadResult(
                    savedName = obj.optString("file_name", pending.fileName),
                    size = obj.optLong("size", pending.totalSize.coerceAtLeast(0L))
                )
            }
        } finally {
            runCatching { client.connectionPool.evictAll() }
            runCatching { client.dispatcher.executorService.shutdown() }
        }
    }

    private suspend fun resolveTarget(context: Context, prefs: AppPrefs): Pair<String, Int> {
        val lastIp = prefs.lastPcIp.trim()
        if (lastIp.isNotEmpty()) {
            return lastIp to prefs.lastPcPort
        }
        val found = LanDiscoverer(context).discover(CryptoUtil.deviceIdHash16(prefs.deviceId), 2500L)
            ?: throw IOException("未在当前 WiFi 中发现已配对电脑")
        if (!found.certFp.equals(prefs.pcCertFp, ignoreCase = true)) {
            throw IOException("发现的设备证书指纹与已配对电脑不匹配")
        }
        prefs.lastPcIp = found.ip
        prefs.lastPcPort = found.port
        return found.ip to found.port
    }

    private fun queryMeta(context: Context, uri: Uri): Pair<String, Long> {
        var name = ""
        var size = -1L
        runCatching {
            context.contentResolver.query(
                uri,
                arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE),
                null,
                null,
                null
            )?.use { c ->
                if (c.moveToFirst()) {
                    val nameIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                    if (nameIdx >= 0 && !c.isNull(nameIdx)) {
                        name = c.getString(nameIdx).orEmpty()
                    }
                    val sizeIdx = c.getColumnIndex(OpenableColumns.SIZE)
                    if (sizeIdx >= 0 && !c.isNull(sizeIdx)) {
                        size = c.getLong(sizeIdx)
                    }
                }
            }
        }
        if (name.isBlank()) {
            name = uri.lastPathSegment?.substringAfterLast('/')?.ifBlank { null }
                ?: "file_${System.currentTimeMillis()}.bin"
        }
        return name to size
    }
}
