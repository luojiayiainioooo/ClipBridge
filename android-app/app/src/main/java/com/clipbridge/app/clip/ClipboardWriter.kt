package com.clipbridge.app.clip

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import androidx.core.content.FileProvider
import java.io.File

class ClipboardWriter(private val context: Context) {

    private val clipboardManager: ClipboardManager?
        get() = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager

    fun writeText(text: String) {
        try {
            val cm = clipboardManager ?: return
            cm.setPrimaryClip(ClipData.newPlainText("ClipBridge", text))
        } catch (_: Throwable) {
        }
    }

    fun writeImagePng(pngBytes: ByteArray): String? {
        if (!isPng(pngBytes)) return null
        return try {
            val cm = clipboardManager ?: return null
            val dir = File(context.cacheDir, "clip_images")
            if (!dir.exists() && !dir.mkdirs() && !dir.exists()) return null

            val file = File(dir, "clip_${System.currentTimeMillis()}.png")
            file.outputStream().use { it.write(pngBytes) }
            pruneOldImages(dir)

            val uri = FileProvider.getUriForFile(
                context,
                "${context.packageName}.fileprovider",
                file
            )
            val clip = ClipData.newUri(context.contentResolver, "ClipBridge Image", uri)
            cm.setPrimaryClip(clip)
            file.absolutePath
        } catch (_: Throwable) {
            null
        }
    }

    private fun isPng(bytes: ByteArray): Boolean =
        bytes.size >= 4 &&
            bytes[0] == 0x89.toByte() &&
            bytes[1] == 0x50.toByte() &&
            bytes[2] == 0x4E.toByte() &&
            bytes[3] == 0x47.toByte()

    private fun pruneOldImages(dir: File) {
        try {
            val files = dir.listFiles { f ->
                f.isFile && f.name.startsWith("clip_") && f.name.endsWith(".png")
            } ?: return
            if (files.size <= MAX_KEEP) return
            files.sortedByDescending { it.lastModified() }
                .drop(MAX_KEEP)
                .forEach { it.delete() }
        } catch (_: Throwable) {
        }
    }

    companion object {
        private const val MAX_KEEP = 30
    }
}
