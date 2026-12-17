package com.clipbridge.app.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import androidx.core.content.ContextCompat
import com.clipbridge.app.data.AppPrefs

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action == Intent.ACTION_BOOT_COMPLETED) {
            if (AppPrefs(context).isPaired) {
                val svc = Intent(context, SyncForegroundService::class.java).apply {
                    action = SyncForegroundService.ACTION_START
                }
                ContextCompat.startForegroundService(context, svc)
            }
        }
    }
}
