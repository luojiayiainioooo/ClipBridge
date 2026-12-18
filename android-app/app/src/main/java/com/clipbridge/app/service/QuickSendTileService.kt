package com.clipbridge.app.service

import android.content.Intent
import android.os.Build
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import android.widget.Toast
import androidx.core.content.ContextCompat
import com.clipbridge.app.data.AppPrefs

/**
 * 系统下拉控制中心快捷磁贴：
 * 面向未 Root / 未启用 Shizuku 的用户，在任意界面下拉点击一次即可立即将当前剪贴板发送到电脑。
 */
class QuickSendTileService : TileService() {

    override fun onStartListening() {
        super.onStartListening()
        val tile = qsTile ?: return
        val paired = AppPrefs(this).isPaired
        tile.label = "发剪贴板"
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            tile.subtitle = if (paired) "ClipBridge" else "未配对"
        }
        tile.state = if (paired) Tile.STATE_ACTIVE else Tile.STATE_INACTIVE
        tile.updateTile()
    }

    override fun onClick() {
        super.onClick()
        if (!AppPrefs(this).isPaired) {
            Toast.makeText(this, "请先打开 ClipBridge 完成电脑配对", Toast.LENGTH_SHORT).show()
            return
        }
        val intent = Intent(this, SyncForegroundService::class.java).apply {
            action = SyncForegroundService.ACTION_MANUAL_SEND
        }
        runCatching {
            ContextCompat.startForegroundService(this, intent)
            Toast.makeText(this, "已触发发送当前剪贴板", Toast.LENGTH_SHORT).show()
        }.onFailure {
            Toast.makeText(this, "请在 ClipBridge 内发送", Toast.LENGTH_SHORT).show()
        }
    }
}
