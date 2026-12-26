package com.clipbridge.app.clip

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.net.Uri
import android.os.Binder
import android.os.IBinder
import android.os.Parcel
import android.util.Base64
import android.util.Log
import com.clipbridge.app.net.FileUploader
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import org.json.JSONObject
import rikka.shizuku.Shizuku
import rikka.shizuku.ShizukuBinderWrapper
import rikka.shizuku.SystemServiceHelper
import java.io.BufferedReader
import java.io.ByteArrayOutputStream
import java.io.InputStreamReader
import java.lang.reflect.InvocationHandler
import java.lang.reflect.Method
import java.lang.reflect.Proxy
import java.util.concurrent.atomic.AtomicBoolean

data class ClipPayload(
    val type: String,
    val text: String?,
    val imagePng: ByteArray?,
    val width: Int = 0,
    val height: Int = 0
)

class ShizukuClipboardMonitor(
    private val context: Context,
    private val onPrivilegeChanged: () -> Unit = {},
    private val onClipChanged: (ClipPayload) -> Unit
) {

    private val clipboardManager =
        context.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager

    @OptIn(ExperimentalCoroutinesApi::class)
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO.limitedParallelism(2))
    private val emitting = AtomicBoolean(false)

    private var localListener: ClipboardManager.OnPrimaryClipChangedListener? = null
    private var shizukuListenerProxy: Any? = null
    private var clipListenerBinder: ClipListenerBinder? = null
    private var rootJob: Job? = null
    @Volatile private var rootProcess: Process? = null
    @Volatile var isRootActive: Boolean = false
        private set
    private var shizukuBinderHooked = false

    private val shizukuBinderReceivedListener = Shizuku.OnBinderReceivedListener {
        // 若用户后续启动了 Shizuku，立即无缝切回零额外进程的 Shizuku 通道并回收 RootClipDaemon 内存。
        if (isShizukuBinderGranted() && shizukuListenerProxy == null) {
            scope.launch {
                try {
                    registerShizukuListener()
                    if (shizukuListenerProxy != null || clipListenerBinder != null) {
                        stopRootDaemonOnly()
                        onPrivilegeChanged()
                    }
                } catch (_: Throwable) {
                }
            }
        }
    }

    private val descriptor = "android.content.IOnPrimaryClipChangedListener"

    private val dispatchCode: Int by lazy {
        try {
            val stub = Class.forName("$descriptor\$Stub")
            stub.getField("TRANSACTION_dispatchPrimaryClipChanged").getInt(null)
        } catch (_: Throwable) {
            IBinder.FIRST_CALL_TRANSACTION
        }
    }

    private fun isShizukuBinderGranted(): Boolean = try {
        Shizuku.pingBinder() &&
            Shizuku.checkSelfPermission() == PackageManager.PERMISSION_GRANTED
    } catch (_: Throwable) {
        false
    }

    fun isShizukuAvailable(): Boolean = isRootActive || isShizukuBinderGranted()

    fun start() {
        if (!shizukuBinderHooked) {
            shizukuBinderHooked = true
            runCatching { Shizuku.addBinderReceivedListener(shizukuBinderReceivedListener) }
        }
        if (localListener == null) {
            val ll = ClipboardManager.OnPrimaryClipChangedListener { triggerChange() }
            localListener = ll
            try {
                clipboardManager.addPrimaryClipChangedListener(ll)
            } catch (t: Throwable) {
                Log.w(TAG, "addPrimaryClipChangedListener failed", t)
            }
        }
        // 优先走 Shizuku（复用已有系统通道，零额外 JVM 内存开销）；仅无 Shizuku 时才回退 RootClipDaemon。
        var shizukuRegistered = false
        if (isShizukuBinderGranted()) {
            try {
                registerShizukuListener()
                shizukuRegistered = shizukuListenerProxy != null || clipListenerBinder != null
            } catch (t: Throwable) {
                Log.w(TAG, "shizuku register failed", t)
            }
        }
        if (!shizukuRegistered) {
            startRootDaemonIfAvailable()
        }
    }

    private fun startRootDaemonIfAvailable() {
        if (rootJob?.isActive == true) return
        rootJob = scope.launch {
            while (isActive) {
                val apkPath = context.applicationInfo.sourceDir
                if (!apkPath.startsWith("/data/app/") || apkPath.any { it == '\'' || it == '"' || it == ';' || it == '`' || it == '$' || it == '\n' }) {
                    Log.w(TAG, "RootClipDaemon: unexpected apkPath")
                    break
                }
                var proc: Process? = null
                var becameReady = false
                try {
                    // 仅在无 Shizuku 时才启用 Root 守护，并限制 ART 堆上下限以压低常驻内存。
                    val pb = ProcessBuilder(
                        "su", "1000", "-c",
                        "exec /system/bin/app_process64 -Xms1m -Xmx8m /system/bin com.clipbridge.app.clip.RootClipDaemon"
                    )
                    pb.environment()["CLASSPATH"] = apkPath
                    pb.redirectErrorStream(false)
                    proc = pb.start()
                    rootProcess = proc
                    val reader = BufferedReader(InputStreamReader(proc.inputStream, Charsets.UTF_8))
                    var line: String?
                    while (isActive) {
                        line = reader.readLine() ?: break
                        val trimmed = line.trim()
                        if (!trimmed.startsWith("{")) continue
                        try {
                            val obj = JSONObject(trimmed)
                            when (obj.optString("type")) {
                                "status" -> {
                                    val ready = obj.optString("status") == "ready"
                                    isRootActive = ready
                                    if (ready) {
                                        becameReady = true
                                        onPrivilegeChanged()
                                    }
                                    Log.i(TAG, "RootClipDaemon: ${obj.optString("status")} ${obj.optString("msg")}")
                                }
                                "text" -> {
                                    val b64 = obj.optString("b64")
                                    if (b64.isNotEmpty()) {
                                        val raw = Base64.decode(b64, Base64.DEFAULT)
                                        if (raw.size <= MAX_TEXT_BYTES) {
                                            onClipChanged(ClipPayload("text", String(raw, Charsets.UTF_8), null))
                                        }
                                    }
                                }
                                "uri" -> {
                                    val uriStr = obj.optString("uri")
                                    if (uriStr.isNotEmpty()) {
                                        val parsed = Uri.parse(uriStr)
                                        if (FileUploader.isAllowedShareUri(context, parsed)) {
                                            val payload = handleImageUri(parsed)
                                            if (payload != null) onClipChanged(payload)
                                        }
                                    }
                                }
                            }
                        } catch (_: Throwable) {
                        }
                    }
                } catch (t: Throwable) {
                    Log.w(TAG, "RootClipDaemon failed: ${t.message}")
                    isRootActive = false
                    break
                } finally {
                    val wasActive = isRootActive
                    isRootActive = false
                    runCatching { proc?.outputStream?.close() }
                    runCatching { proc?.destroy() }
                    if (rootProcess === proc) rootProcess = null
                    if (wasActive) onPrivilegeChanged()
                }
                // If su exited without ever becoming ready (e.g. denied or no root), stop retrying to avoid repeated root prompts.
                if (!becameReady) break
                delay(3000L)
            }
        }
    }

    private fun stopRootDaemonOnly() {
        rootJob?.cancel()
        rootJob = null
        runCatching { rootProcess?.outputStream?.close() }
        runCatching { rootProcess?.destroy() }
        rootProcess = null
        isRootActive = false
    }

    fun stop() {
        stopRootDaemonOnly()
        if (shizukuBinderHooked) {
            shizukuBinderHooked = false
            runCatching { Shizuku.removeBinderReceivedListener(shizukuBinderReceivedListener) }
        }
        localListener?.let {
            try {
                clipboardManager.removePrimaryClipChangedListener(it)
            } catch (_: Throwable) {
            }
        }
        localListener = null
        try {
            unregisterShizukuListener()
        } catch (_: Throwable) {
        }
    }

    fun destroy() {
        stop()
        try {
            scope.cancel()
        } catch (_: Throwable) {
        }
    }

    fun manualReadAndEmit() {
        triggerChange()
    }

    private inner class ClipListenerBinder : Binder() {
        override fun onTransact(code: Int, data: Parcel, reply: Parcel?, flags: Int): Boolean {
            if (code == dispatchCode) {
                try {
                    data.enforceInterface(descriptor)
                } catch (_: Throwable) {
                }
                triggerChange()
                return true
            }
            return try {
                super.onTransact(code, data, reply, flags)
            } catch (_: Throwable) {
                true
            }
        }
    }

    private fun triggerChange() {
        if (!emitting.compareAndSet(false, true)) return
        scope.launch {
            try {
                readAndEmit()
            } catch (t: Throwable) {
                Log.w(TAG, "readAndEmit failed", t)
            } finally {
                emitting.set(false)
            }
        }
    }

    private fun registerShizukuListener() {
        if (shizukuListenerProxy != null) return
        val binder = ClipListenerBinder()
        clipListenerBinder = binder

        val iface = Class.forName(descriptor)
        val handler = InvocationHandler { _, method: Method, _ ->
            if (method.name == "asBinder") {
                binder
            } else {
                if (method.name == "dispatchPrimaryClipChanged") {
                    triggerChange()
                }
                defaultValueFor(method.returnType)
            }
        }
        val proxy = Proxy.newProxyInstance(iface.classLoader, arrayOf(iface), handler)
        shizukuListenerProxy = proxy

        val iClipboard = getIClipboard() ?: run {
            Log.w(TAG, "iClipboard null, cannot register shizuku listener")
            shizukuListenerProxy = null
            clipListenerBinder = null
            return
        }

        val methods = iClipboard.javaClass.methods
            .filter {
                it.name == "addPrimaryClipChangedListener" &&
                    it.parameterCount >= 1 &&
                    it.parameterTypes[0].name == descriptor
            }
            .sortedBy { it.parameterCount }

        for (m in methods) {
            val args = buildListenerArgs(m.parameterTypes, proxy) ?: continue
            try {
                m.invoke(iClipboard, *args)
                Log.d(TAG, "shizuku listener registered (${m.parameterCount} params)")
                return
            } catch (t: Throwable) {
                Log.w(TAG, "addPrimaryClipChangedListener(${m.parameterCount}) failed", t)
            }
        }
        Log.w(TAG, "no compatible addPrimaryClipChangedListener method")
    }

    private fun unregisterShizukuListener() {
        val proxy = shizukuListenerProxy ?: return
        try {
            val iClipboard = getIClipboard() ?: return
            val methods = iClipboard.javaClass.methods.filter {
                it.name == "removePrimaryClipChangedListener" &&
                    it.parameterCount >= 1 &&
                    it.parameterTypes[0].name == descriptor
            }
            for (m in methods) {
                val args = buildListenerArgs(m.parameterTypes, proxy) ?: continue
                try {
                    m.invoke(iClipboard, *args)
                    break
                } catch (_: Throwable) {
                }
            }
        } catch (_: Throwable) {
        } finally {
            shizukuListenerProxy = null
            clipListenerBinder = null
        }
    }

    private fun getIClipboard(): Any? {
        return try {
            val clipboardBinder = SystemServiceHelper.getSystemService("clipboard")
            val wrapped = ShizukuBinderWrapper(clipboardBinder)
            val stubClass = Class.forName("android.content.IClipboard\$Stub")
            stubClass.getMethod("asInterface", IBinder::class.java).invoke(null, wrapped)
        } catch (t: Throwable) {
            Log.w(TAG, "getIClipboard failed", t)
            null
        }
    }

    private fun buildListenerArgs(
        paramTypes: Array<Class<*>>,
        listener: Any
    ): Array<Any?>? {
        val args = arrayOfNulls<Any?>(paramTypes.size)
        args[0] = listener
        var stringIndex = 0
        for (i in 1 until paramTypes.size) {
            val t = paramTypes[i]
            args[i] = when (t.name) {
                "java.lang.String" -> {
                    val v = if (stringIndex == 0) "com.android.shell" else null
                    stringIndex++
                    v
                }
                "int" -> 0
                "long" -> 0L
                else -> return null
            }
        }
        return args
    }

    private fun buildGetArgs(paramTypes: Array<Class<*>>): Array<Any?>? {
        val args = arrayOfNulls<Any?>(paramTypes.size)
        var stringIndex = 0
        for (i in paramTypes.indices) {
            val t = paramTypes[i]
            args[i] = when (t.name) {
                "java.lang.String" -> {
                    val v = if (stringIndex == 0) "com.android.shell" else null
                    stringIndex++
                    v
                }
                "int" -> 0
                "long" -> 0L
                else -> return null
            }
        }
        return args
    }

    private fun defaultValueFor(returnType: Class<*>): Any? = when (returnType) {
        Void.TYPE -> null
        java.lang.Boolean.TYPE -> false
        java.lang.Integer.TYPE -> 0
        java.lang.Long.TYPE -> 0L
        else -> null
    }

    private fun readClipThroughShizuku(): ClipData? {
        return try {
            val iClipboard = getIClipboard() ?: return null
            val methods = iClipboard.javaClass.methods
                .filter { it.name == "getPrimaryClip" && it.parameterCount in 1..4 }
                .sortedBy { it.parameterCount }
            for (m in methods) {
                val args = buildGetArgs(m.parameterTypes) ?: continue
                try {
                    val r = m.invoke(iClipboard, *args)
                    if (r is ClipData) return r
                } catch (_: Throwable) {
                }
            }
            null
        } catch (t: Throwable) {
            Log.w(TAG, "readClipThroughShizuku failed", t)
            null
        }
    }

    private suspend fun readAndEmit() {
        val clip: ClipData? = try {
            readClipThroughShizuku() ?: clipboardManager.primaryClip
        } catch (_: Throwable) {
            try {
                clipboardManager.primaryClip
            } catch (_: Throwable) {
                null
            }
        }
        if (clip == null) return
        val desc = clip.description ?: return

        try {
            val extras = desc.extras
            if (extras != null && extras.getBoolean(EXTRA_IS_SENSITIVE, false)) {
                return
            }
        } catch (_: Throwable) {
            // Fail-Closed: 无法确认是否敏感内容时拒绝同步
            return
        }

        if (clip.itemCount <= 0) return
        val item = clip.getItemAt(0) ?: return

        val mime = try {
            desc.getMimeType(0)
        } catch (_: Throwable) {
            null
        }
        val uri = item.uri
        if (uri != null && mime != null && mime.startsWith("image/")) {
            val payload = handleImageUri(uri)
            if (payload != null) onClipChanged(payload)
            return
        }

        try {
            val text = item.coerceToText(context)?.toString()
            if (!text.isNullOrEmpty()) {
                val bytes = text.toByteArray(Charsets.UTF_8)
                if (bytes.size <= MAX_TEXT_BYTES) {
                    onClipChanged(ClipPayload("text", text, null))
                }
            }
        } catch (t: Throwable) {
            Log.w(TAG, "text extract failed", t)
        }
    }

    private fun handleImageUri(uri: Uri): ClipPayload? {
        return try {
            val resolver = context.contentResolver
            val bytes: ByteArray = resolver.openInputStream(uri)?.use { input ->
                val out = ByteArrayOutputStream()
                val buf = ByteArray(64 * 1024)
                var total = 0L
                while (true) {
                    val n = input.read(buf)
                    if (n <= 0) break
                    total += n
                    if (total > MAX_IMAGE_BYTES) return null
                    out.write(buf, 0, n)
                }
                out.toByteArray()
            } ?: return null

            if (bytes.size > MAX_IMAGE_BYTES) return null

            val opts = BitmapFactory.Options().apply { inJustDecodeBounds = true }
            BitmapFactory.decodeByteArray(bytes, 0, bytes.size, opts)
            val width = opts.outWidth
            val height = opts.outHeight
            if (width <= 0 || height <= 0) return null
            val maxPixels = 16L * 1024L * 1024L
            var sampleSize = 1
            while ((width.toLong() / sampleSize) * (height.toLong() / sampleSize) > maxPixels) {
                sampleSize *= 2
            }

            val isPng = bytes.size >= 4 &&
                bytes[0] == 0x89.toByte() &&
                bytes[1] == 0x50.toByte() &&
                bytes[2] == 0x4E.toByte() &&
                bytes[3] == 0x47.toByte()

            val pngBytes: ByteArray = if (isPng && sampleSize == 1) {
                bytes
            } else {
                val decodeOpts = BitmapFactory.Options().apply { inSampleSize = sampleSize }
                val bmp = BitmapFactory.decodeByteArray(bytes, 0, bytes.size, decodeOpts) ?: return null
                try {
                    val out = ByteArrayOutputStream()
                    bmp.compress(Bitmap.CompressFormat.PNG, 100, out)
                    val result = out.toByteArray()
                    if (result.size > MAX_IMAGE_BYTES) return null
                    result
                } finally {
                    bmp.recycle()
                }
            }
            ClipPayload("image", null, pngBytes, width, height)
        } catch (t: Throwable) {
            Log.w(TAG, "handleImageUri failed", t)
            null
        }
    }

    companion object {
        private const val TAG = "ShizukuClipMonitor"
        private const val MAX_IMAGE_BYTES = 15 * 1024 * 1024
        private const val MAX_TEXT_BYTES = 2 * 1024 * 1024
        private const val EXTRA_IS_SENSITIVE = "android.content.extra.IS_SENSITIVE"
    }
}
