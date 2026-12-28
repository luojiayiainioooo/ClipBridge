package com.clipbridge.app.service

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import androidx.core.content.ContextCompat
import com.clipbridge.app.data.AppPrefs

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val act = intent.action
        if (act == Intent.ACTION_BOOT_COMPLETED ||
            act == Intent.ACTION_USER_UNLOCKED ||
            act == Intent.ACTION_MY_PACKAGE_REPLACED
        ) {
            if (AppPrefs(context).isPaired) {
                WifiWakeScheduler.armAll(context)
                WifiWakeScheduler.tryStartSyncService(context, act ?: "BootReceiver")
            }
        }
    }
}
