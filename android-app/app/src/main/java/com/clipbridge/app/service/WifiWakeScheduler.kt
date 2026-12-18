package com.clipbridge.app.service

import android.app.PendingIntent
import android.app.job.JobInfo
import android.app.job.JobParameters
import android.app.job.JobScheduler
import android.app.job.JobService
import android.content.BroadcastReceiver
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.Build
import android.util.Log
import androidx.core.content.ContextCompat
import com.clipbridge.app.data.AppPrefs

/**
 * 系统级“回家连入 WiFi 自动拉起”调度器。
 *
 * 组合两套 Android 原生离线唤醒机制（进程彻底被系统杀死后仍生效）：
 * 1. ConnectivityManager.registerNetworkCallback(wifiRequest, PendingIntent)：WiFi 一上线秒级唤醒；
 * 2. JobScheduler (NETWORK_TYPE_UNMETERED + persisted)：出门断网/超时/重启后由系统在连入 WiFi 时拉起，
 *    外加 15 分钟 WiFi 保底巡检。
 */
object WifiWakeScheduler {
    private const val TAG = "WifiWakeScheduler"
    private const val JOB_ID_WIFI_WAKE = 2101
    private const val JOB_ID_PERIODIC_GUARD = 2102
    private const val ACTION_WIFI_AVAILABLE = "com.clipbridge.app.action.WIFI_AVAILABLE_WAKE"

    fun armAll(context: Context) {
        val appCtx = context.applicationContext
        if (!AppPrefs(appCtx).isPaired) return
        registerSystemWifiPendingIntent(appCtx)
        schedulePeriodicGuardJob(appCtx)
    }

    fun registerSystemWifiPendingIntent(context: Context) {
        val appCtx = context.applicationContext
        runCatching {
            val cm = appCtx.getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
            val req = NetworkRequest.Builder()
                .addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
                .build()
            cm.registerNetworkCallback(req, buildWakePendingIntent(appCtx))
        }.onFailure {
            Log.w(TAG, "registerSystemWifiPendingIntent failed: ${it.message}")
        }
    }

    fun scheduleWifiWakeJob(context: Context, minLatencyMs: Long = 0L) {
        val appCtx = context.applicationContext
        if (!AppPrefs(appCtx).isPaired) return
        runCatching {
            val js = appCtx.getSystemService(Context.JOB_SCHEDULER_SERVICE) as JobScheduler
            val info = JobInfo.Builder(
                JOB_ID_WIFI_WAKE,
                ComponentName(appCtx, WifiWakeJobService::class.java)
            )
                .setRequiredNetworkType(JobInfo.NETWORK_TYPE_UNMETERED)
                .setPersisted(true)
                .apply {
                    if (minLatencyMs > 0L) setMinimumLatency(minLatencyMs)
                }
                .build()
            js.schedule(info)
        }.onFailure {
            Log.w(TAG, "scheduleWifiWakeJob failed: ${it.message}")
        }
    }

    fun schedulePeriodicGuardJob(context: Context) {
        val appCtx = context.applicationContext
        if (!AppPrefs(appCtx).isPaired) return
        runCatching {
            val js = appCtx.getSystemService(Context.JOB_SCHEDULER_SERVICE) as JobScheduler
            if (js.getPendingJob(JOB_ID_PERIODIC_GUARD) != null) return
            val info = JobInfo.Builder(
                JOB_ID_PERIODIC_GUARD,
                ComponentName(appCtx, WifiWakeJobService::class.java)
            )
                .setRequiredNetworkType(JobInfo.NETWORK_TYPE_UNMETERED)
                .setPeriodic(15 * 60_000L)
                .setPersisted(true)
                .build()
            js.schedule(info)
        }.onFailure {
            Log.w(TAG, "schedulePeriodicGuardJob failed: ${it.message}")
        }
    }

    fun cancelAll(context: Context) {
        val appCtx = context.applicationContext
        runCatching {
            val js = appCtx.getSystemService(Context.JOB_SCHEDULER_SERVICE) as JobScheduler
            js.cancel(JOB_ID_WIFI_WAKE)
            js.cancel(JOB_ID_PERIODIC_GUARD)
        }
        runCatching {
            val cm = appCtx.getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
            cm.unregisterNetworkCallback(buildWakePendingIntent(appCtx))
        }
    }

    fun isOnWifi(context: Context): Boolean {
        return runCatching {
            val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
            val caps = cm.activeNetwork?.let { cm.getNetworkCapabilities(it) }
            caps?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true
        }.getOrDefault(false)
    }

    fun tryStartSyncService(context: Context, reason: String) {
        val appCtx = context.applicationContext
        if (!AppPrefs(appCtx).isPaired) return
        val svc = Intent(appCtx, SyncForegroundService::class.java).apply {
            action = SyncForegroundService.ACTION_START
        }
        runCatching {
            ContextCompat.startForegroundService(appCtx, svc)
            Log.i(TAG, "Started SyncForegroundService via $reason")
        }.onFailure { err ->
            Log.w(TAG, "startForegroundService failed via $reason: ${err.message}")
            // 若 Android 12+ 后台启动受限，延迟再通过 JobScheduler 重试
            scheduleWifiWakeJob(appCtx, 5_000L)
        }
    }

    private fun buildWakePendingIntent(context: Context): PendingIntent {
        val intent = Intent(context, WifiWakeReceiver::class.java).apply {
            action = ACTION_WIFI_AVAILABLE
        }
        val flags = PendingIntent.FLAG_UPDATE_CURRENT or
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) PendingIntent.FLAG_IMMUTABLE else 0
        return PendingIntent.getBroadcast(context, 2101, intent, flags)
    }
}

class WifiWakeReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (!AppPrefs(context).isPaired) return
        if (WifiWakeScheduler.isOnWifi(context)) {
            WifiWakeScheduler.tryStartSyncService(context, "WifiWakeReceiver")
        }
    }
}

class WifiWakeJobService : JobService() {
    override fun onStartJob(params: JobParameters?): Boolean {
        val appCtx = applicationContext
        if (AppPrefs(appCtx).isPaired) {
            WifiWakeScheduler.registerSystemWifiPendingIntent(appCtx)
            if (WifiWakeScheduler.isOnWifi(appCtx)) {
                WifiWakeScheduler.tryStartSyncService(appCtx, "WifiWakeJob(${params?.jobId})")
            }
        }
        // 已异步触发服务启动，立即结束 Job，不额外占用系统后台配额。
        return false
    }

    override fun onStopJob(params: JobParameters?): Boolean = false
}
