package com.clipbridge.app.clip

import android.content.ClipData
import android.os.Binder
import android.os.IBinder
import android.os.Looper
import android.os.Parcel
import android.util.Base64
import org.json.JSONObject
import java.lang.reflect.Method
import java.lang.reflect.Proxy

/**
 * 独立运行于 `su -c "CLASSPATH=<apk> app_process64 /system/bin com.clipbridge.app.clip.RootClipDaemon"` 的
 * 极简事件驱动 Root 剪贴板守护进程。
 * 零轮询、零第三方依赖，兼容 Android 10 - 17 (SDK 29 - 37)。
 */
object RootClipDaemon {

    private const val LISTENER_DESCRIPTOR = "android.content.IOnPrimaryClipChangedListener"
    private const val EXTRA_IS_SENSITIVE = "android.content.extra.IS_SENSITIVE"
    private const val MAX_TEXT_BYTES = 2 * 1024 * 1024

    @JvmStatic
    fun main(args: Array<String>) {
        // Exit immediately if parent process dies/closes stdin pipe (prevents orphan daemon memory leaks).
        if (!args.contains("--probe")) {
            Thread({
                try {
                    while (System.`in`.read() != -1) {
                        // Drain keepalive bytes if any
                    }
                } catch (_: Throwable) {
                }
                System.exit(0)
            }, "parent-watchdog").apply {
                isDaemon = true
                start()
            }
        }
        try {
            Looper.prepareMainLooper()
            val smClass = Class.forName("android.os.ServiceManager")
            val getService = smClass.getMethod("getService", String::class.java)
            val binder = getService.invoke(null, "clipboard") as? IBinder
                ?: error("clipboard service binder is null")

            val stubClass = Class.forName("android.content.IClipboard\$Stub")
            val asInterface = stubClass.getMethod("asInterface", IBinder::class.java)
            val clipboard = asInterface.invoke(null, binder)
                ?: error("IClipboard.asInterface returned null")

            val listenerInterface = Class.forName(LISTENER_DESCRIPTOR)
            val txCode = resolveDispatchTxCode()

            val rawBinder = object : Binder() {
                override fun onTransact(code: Int, data: Parcel, reply: Parcel?, flags: Int): Boolean {
                    if (code == txCode) {
                        runCatching { data.enforceInterface(LISTENER_DESCRIPTOR) }
                        onClipEvent(clipboard)
                        return true
                    }
                    return super.onTransact(code, data, reply, flags)
                }
            }

            val listenerObj = buildListenerAdapter(listenerInterface, rawBinder)
            val registered = registerListener(clipboard, listenerObj, listenerInterface)
            if (!registered) {
                emitStatus("error", "failed to register IClipboard listener")
                return
            }

            emitStatus("ready", "root_clipboard_daemon_active")
            if (args.contains("--probe")) {
                onClipEvent(clipboard)
                return
            }
            Looper.loop()
        } catch (t: Throwable) {
            emitStatus("error", "${t.javaClass.simpleName}: ${t.message}")
        }
    }

    private fun resolveDispatchTxCode(): Int {
        return runCatching {
            val stub = Class.forName("$LISTENER_DESCRIPTOR\$Stub")
            val f = stub.getDeclaredField("TRANSACTION_dispatchPrimaryClipChanged")
            f.isAccessible = true
            f.getInt(null)
        }.getOrDefault(IBinder.FIRST_CALL_TRANSACTION)
    }

    private fun buildListenerAdapter(listenerInterface: Class<*>, binder: Binder): Any {
        // 优先尝试通过 IOnPrimaryClipChangedListener$Stub.asInterface(binder) 或动态代理实现 asBinder()
        return runCatching {
            val stubClass = Class.forName("$LISTENER_DESCRIPTOR\$Stub")
            val asIf = stubClass.getMethod("asInterface", IBinder::class.java)
            asIf.invoke(null, binder)!!
        }.getOrElse {
            Proxy.newProxyInstance(
                listenerInterface.classLoader,
                arrayOf(listenerInterface)
            ) { _, method, _ ->
                if (method.name == "asBinder") binder else null
            }
        }
    }

    private fun registerListener(clipboard: Any, listener: Any, listenerInterface: Class<*>): Boolean {
        val methods = clipboard.javaClass.methods.filter {
            it.name == "addPrimaryClipChangedListener" &&
                it.parameterTypes.isNotEmpty() &&
                it.parameterTypes[0].isAssignableFrom(listenerInterface)
        }.sortedByDescending { it.parameterTypes.size }

        val myUid = android.os.Process.myUid()
        val pkgs = when (myUid) {
            1000 -> listOf("android")
            2000 -> listOf("com.android.shell")
            else -> listOf("android", "com.android.shell", "com.clipbridge.app")
        }
        for (pkg in pkgs) {
            for (m in methods) {
                val args = buildArgsForMethod(m, listener, pkg) ?: continue
                val ok = runCatching {
                    m.invoke(clipboard, *args)
                    true
                }.getOrDefault(false)
                if (ok) return true
            }
        }
        return false
    }

    private fun readPrimaryClip(clipboard: Any): ClipData? {
        val methods = clipboard.javaClass.methods.filter {
            it.name == "getPrimaryClip"
        }.sortedByDescending { it.parameterTypes.size }

        val myUid = android.os.Process.myUid()
        val pkgs = when (myUid) {
            1000 -> listOf("android")
            2000 -> listOf("com.android.shell")
            else -> listOf("android", "com.android.shell", "com.clipbridge.app")
        }
        var lastErr: String? = null
        for (pkg in pkgs) {
            for (m in methods) {
                val args = buildArgsForMethod(m, null, pkg) ?: continue
                try {
                    val res = m.invoke(clipboard, *args) as? ClipData
                    if (res != null) return res
                    lastErr = "${m.name}(${m.parameterTypes.joinToString(",") { it.simpleName }},$pkg): returned null"
                } catch (t: Throwable) {
                    val cause = t.cause ?: t
                    lastErr = "${m.name}(${m.parameterTypes.size},$pkg): ${cause.javaClass.simpleName}: ${cause.message}"
                }
            }
        }
        if (lastErr != null) {
            emitStatus("read_err", lastErr)
        }
        return null
    }

    private fun buildArgsForMethod(m: Method, listener: Any?, pkg: String): Array<Any?>? {
        val types = m.parameterTypes
        val out = arrayOfNulls<Any>(types.size)
        var stringIdx = 0
        for (i in types.indices) {
            val t = types[i]
            out[i] = when {
                i == 0 && listener != null -> listener
                t == String::class.java -> {
                    val v = if (stringIdx == 0) pkg else null
                    stringIdx++
                    v
                }
                t == Int::class.javaPrimitiveType || t == Int::class.javaObjectType -> 0
                t == Boolean::class.javaPrimitiveType || t == Boolean::class.javaObjectType -> false
                else -> return null
            }
        }
        return out
    }

    private fun onClipEvent(clipboard: Any) {
        try {
            val clip = readPrimaryClip(clipboard) ?: return
            val desc = clip.description ?: return
            // Fail-Closed: 敏感标记检查异常直接跳过
            val isSensitive = try {
                desc.extras?.getBoolean(EXTRA_IS_SENSITIVE, false) == true
            } catch (_: Throwable) {
                return
            }
            if (isSensitive || clip.itemCount <= 0) return

            val item = clip.getItemAt(0) ?: return
            val mime = runCatching { desc.getMimeType(0) }.getOrNull()
            val uri = item.uri
            if (uri != null && mime != null && mime.startsWith("image/")) {
                val obj = JSONObject().apply {
                    put("type", "uri")
                    put("uri", uri.toString())
                    put("mime", mime)
                }
                synchronized(System.out) {
                    println(obj.toString())
                    System.out.flush()
                }
                return
            }

            val text = item.text?.toString()
            if (!text.isNullOrEmpty()) {
                val raw = text.toByteArray(Charsets.UTF_8)
                if (raw.size <= MAX_TEXT_BYTES) {
                    val obj = JSONObject().apply {
                        put("type", "text")
                        put("b64", Base64.encodeToString(raw, Base64.NO_WRAP))
                    }
                    synchronized(System.out) {
                        println(obj.toString())
                        System.out.flush()
                    }
                }
            }
        } catch (_: Throwable) {
        }
    }

    private fun emitStatus(status: String, msg: String) {
        val obj = JSONObject().apply {
            put("type", "status")
            put("status", status)
            put("msg", msg)
        }
        synchronized(System.out) {
            println(obj.toString())
            System.out.flush()
        }
    }
}
