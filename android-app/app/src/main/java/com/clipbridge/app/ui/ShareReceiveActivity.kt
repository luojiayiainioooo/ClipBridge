package com.clipbridge.app.ui

import android.app.Activity
import android.app.AlertDialog
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.widget.Toast
import androidx.core.content.ContextCompat
import com.clipbridge.app.clip.ClipboardWriter
import com.clipbridge.app.data.AppPrefs
import com.clipbridge.app.net.FileUploader
import com.clipbridge.app.net.PendingUpload
import com.clipbridge.app.service.SyncForegroundService

class ShareReceiveActivity : Activity() {

    companion object {
        private const val MAX_BATCH_FILES = 20
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val keepAlive = runCatching { handleShareIntent(intent) }
            .onFailure { e ->
                Toast.makeText(applicationContext, "分享失败: ${e.message}", Toast.LENGTH_SHORT).show()
            }
            .getOrDefault(false)
        if (!keepAlive) {
            finish()
        }
    }

    // Returns true if a confirmation dialog is shown (Activity will finish on dialog dismiss).
    private fun handleShareIntent(intent: Intent?): Boolean {
        if (intent == null) return false
        val appCtx = applicationContext
        val prefs = AppPrefs(appCtx)
        if (!prefs.isPaired) {
            Toast.makeText(appCtx, "请先打开 ClipBridge 配对电脑", Toast.LENGTH_SHORT).show()
            return false
        }

        val uris = extractUris(intent)
        if (uris.size > MAX_BATCH_FILES) {
            Toast.makeText(appCtx, "单次最多支持发送 $MAX_BATCH_FILES 个文件", Toast.LENGTH_SHORT).show()
            return false
        }

        val prepared = ArrayList<PendingUpload>()
        for (u in uris) {
            FileUploader.prepareUpload(this, u)?.let { prepared.add(it) }
        }

        if (prepared.isEmpty()) {
            val sharedText = intent.getStringExtra(Intent.EXTRA_TEXT)
            if (!sharedText.isNullOrEmpty()) {
                val pcLabel = prefs.pcName.ifEmpty { "电脑" }
                val preview = if (sharedText.length > 120) sharedText.take(120) + "…" else sharedText
                AlertDialog.Builder(this)
                    .setTitle("发送文字到 $pcLabel？")
                    .setMessage(preview)
                    .setPositiveButton("发送") { _, _ ->
                        ClipboardWriter(appCtx).writeText(sharedText)
                        val svc = Intent(appCtx, SyncForegroundService::class.java).apply {
                            action = SyncForegroundService.ACTION_MANUAL_SEND
                        }
                        runCatching { ContextCompat.startForegroundService(appCtx, svc) }
                        Toast.makeText(appCtx, "已发送文字到电脑剪贴板", Toast.LENGTH_SHORT).show()
                        finish()
                    }
                    .setNegativeButton("取消") { _, _ -> finish() }
                    .setOnCancelListener { finish() }
                    .show()
                return true
            }
            Toast.makeText(appCtx, "无法读取分享的文件（无访问权限或格式不支持）", Toast.LENGTH_SHORT).show()
            return false
        }

        val pcLabel = prefs.pcName.ifEmpty { "电脑" }
        val enqueued = SyncForegroundService.enqueueUploads(prepared)
        if (!enqueued) {
            Toast.makeText(appCtx, "传输队列已满，请稍后再试", Toast.LENGTH_SHORT).show()
            return false
        }

        Toast.makeText(
            appCtx,
            if (prepared.size == 1) "正在发送 ${prepared[0].fileName} 到 $pcLabel…" else "正在发送 ${prepared.size} 个文件到 $pcLabel…",
            Toast.LENGTH_SHORT
        ).show()

        val svcIntent = Intent(appCtx, SyncForegroundService::class.java).apply {
            action = SyncForegroundService.ACTION_UPLOAD_FILES
        }
        ContextCompat.startForegroundService(appCtx, svcIntent)
        return false
    }

    @Suppress("DEPRECATION")
    private fun extractUris(intent: Intent): List<Uri> {
        val list = ArrayList<Uri>()
        when (intent.action) {
            Intent.ACTION_SEND -> {
                val u = if (Build.VERSION.SDK_INT >= 33) {
                    intent.getParcelableExtra(Intent.EXTRA_STREAM, Uri::class.java)
                } else {
                    intent.getParcelableExtra(Intent.EXTRA_STREAM)
                }
                if (u != null) list.add(u)
            }
            Intent.ACTION_SEND_MULTIPLE -> {
                val arr = if (Build.VERSION.SDK_INT >= 33) {
                    intent.getParcelableArrayListExtra(Intent.EXTRA_STREAM, Uri::class.java)
                } else {
                    intent.getParcelableArrayListExtra(Intent.EXTRA_STREAM)
                }
                if (arr != null) list.addAll(arr)
            }
        }
        if (list.isEmpty()) {
            val clip = intent.clipData
            if (clip != null) {
                for (i in 0 until clip.itemCount) {
                    clip.getItemAt(i)?.uri?.let { list.add(it) }
                }
            }
        }
        return list
    }
}
