package com.clipbridge.app.net

import android.util.Base64
import com.clipbridge.app.data.CryptoUtil
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import okhttp3.ConnectionPool
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONObject
import java.io.IOException
import java.security.MessageDigest
import java.security.cert.X509Certificate
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLPeerUnverifiedException
import javax.net.ssl.TrustManager
import javax.net.ssl.X509TrustManager

data class PairResult(
    val sharedKey: String,
    val pcName: String,
    val certFp: String
)

private val JSON_MEDIA_TYPE = "application/json; charset=utf-8".toMediaType()

private fun normalizeFp(fp: String): String =
    fp.replace(":", "").replace(" ", "").trim().lowercase()

private fun sha256Hex(data: ByteArray): String {
    val digest = MessageDigest.getInstance("SHA-256").digest(data)
    return digest.joinToString("") { "%02x".format(it) }
}

private class PinnedTrustManager(
    private val expectedCertFp: String
) : X509TrustManager {

    override fun checkServerTrusted(chain: Array<X509Certificate>, authType: String) {
        if (chain.isEmpty()) {
            throw SSLPeerUnverifiedException("Empty certificate chain")
        }
        val actual = normalizeFp(sha256Hex(chain[0].encoded))
        val expected = normalizeFp(expectedCertFp)
        if (actual != expected) {
            throw SSLPeerUnverifiedException(
                "Certificate fingerprint mismatch: expected=$expected actual=$actual"
            )
        }
    }

    override fun checkClientTrusted(chain: Array<X509Certificate>, authType: String) {
        // Not used on client side.
    }

    override fun getAcceptedIssuers(): Array<X509Certificate> = emptyArray()
}

internal fun buildPinnedClient(
    certFp: String,
    forWebSocket: Boolean,
    forUpload: Boolean = false
): OkHttpClient {
    val trustManager = PinnedTrustManager(certFp)
    val sslContext = SSLContext.getInstance("TLS")
    sslContext.init(null, arrayOf<TrustManager>(trustManager), null)

    return OkHttpClient.Builder()
        .sslSocketFactory(sslContext.socketFactory, trustManager)
        .hostnameVerifier { _, _ -> true }
        .connectionPool(ConnectionPool(1, 30, TimeUnit.SECONDS))
        .connectTimeout(10, TimeUnit.SECONDS)
        .writeTimeout(if (forUpload) 0L else 10L, TimeUnit.SECONDS)
        .readTimeout(if (forWebSocket) 0L else if (forUpload) 120L else 15L, TimeUnit.SECONDS)
        .retryOnConnectionFailure(!forUpload)
        .build()
}

suspend fun pairWithPC(
    ip: String,
    port: Int,
    certFp: String,
    pairToken: String,
    pairCode: String,
    deviceId: String,
    deviceName: String
): Result<PairResult> = withContext(Dispatchers.IO) {
    runCatching {
        val client = buildPinnedClient(certFp, forWebSocket = false)
        try {
            val bodyJson = JSONObject().apply {
                put("pair_token", pairToken)
                put("pair_code", pairCode)
                put("device_id", deviceId)
                put("device_name", deviceName)
            }

            val request = Request.Builder()
                .url("https://$ip:$port/api/pair")
                .post(bodyJson.toString().toRequestBody(JSON_MEDIA_TYPE))
                .build()

            client.newCall(request).execute().use { response ->
                val responseText = response.body?.string().orEmpty()
                if (!response.isSuccessful) {
                    throw IOException("Pair failed: HTTP ${response.code} $responseText")
                }

                val obj = JSONObject(responseText)
                val sharedKey = obj.optString("shared_key")
                    .ifEmpty { obj.optString("sharedKey") }
                if (sharedKey.isEmpty()) {
                    throw IOException("Pair failed: missing shared_key")
                }

                val pcName = obj.optString("pc_name")
                    .ifEmpty { obj.optString("pcName") }
                // 严禁使用服务端 JSON 响应覆盖已通过 TLS Pinning 校验的证书指纹
                PairResult(sharedKey = sharedKey, pcName = pcName, certFp = normalizeFp(certFp))
            }
        } finally {
            runCatching { client.connectionPool.evictAll() }
            runCatching { client.dispatcher.executorService.shutdown() }
        }
    }
}

class SyncWebSocketClient {

    enum class State { DISCONNECTED, CONNECTING, CONNECTED }

    private val _state = MutableStateFlow(State.DISCONNECTED)
    val state: StateFlow<State> = _state.asStateFlow()

    @OptIn(ExperimentalCoroutinesApi::class)
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO.limitedParallelism(2))

    @Volatile
    private var webSocket: WebSocket? = null

    @Volatile
    private var pingJob: Job? = null

    @Volatile
    private var lastActivity: Long = 0L

    @Volatile
    private var pinnedClient: OkHttpClient? = null

    @Volatile
    var lastFailureCode: Int = 0
        private set

    fun connect(
        ip: String,
        port: Int,
        certFp: String,
        deviceId: String,
        sharedKey: String,
        onText: (id: String, hash: String, origin: String, text: String) -> Unit,
        onImage: (id: String, hash: String, origin: String, png: ByteArray, w: Int, h: Int) -> Unit,
        onFileOffer: (id: String, name: String, size: Long, sha256: String, origin: String) -> Unit = { _, _, _, _, _ -> },
        onClosed: (reason: String) -> Unit
    ) {
        val closedCallback = onClosed

        pingJob?.cancel()
        pingJob = null
        val old = webSocket
        webSocket = null
        old?.let { runCatching { it.cancel() } }
        val oldClient = pinnedClient
        pinnedClient = null
        releaseClient(oldClient)

        _state.value = State.CONNECTING
        lastFailureCode = 0

        val ts = System.currentTimeMillis() / 1000
        val nonce = CryptoUtil.randomNonceHex(8)
        val sig = CryptoUtil.hmacSha256Hex(sharedKey, "$deviceId:$ts:$nonce")

        val request = runCatching {
            Request.Builder()
                .url("wss://$ip:$port/ws")
                .header("X-Device-Id", deviceId)
                .header("X-Timestamp", ts.toString())
                .header("X-Nonce", nonce)
                .header("X-Signature", sig)
                .build()
        }.getOrElse { e ->
            _state.value = State.DISCONNECTED
            closedCallback("invalid url: ${e.message}")
            return
        }

        val client = buildPinnedClient(certFp, forWebSocket = true)
        pinnedClient = client

        val listener = object : WebSocketListener() {

            override fun onOpen(webSocket: WebSocket, response: Response) {
                val current = this@SyncWebSocketClient.webSocket
                if (current != null && current !== webSocket) {
                    runCatching { webSocket.close(1000, "stale") }
                    return
                }
                this@SyncWebSocketClient.webSocket = webSocket
                lastActivity = System.currentTimeMillis()
                _state.value = State.CONNECTED
                startPing(webSocket, closedCallback)
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                if (webSocket !== this@SyncWebSocketClient.webSocket) return
                lastActivity = System.currentTimeMillis()

                try {
                    val obj = JSONObject(text)
                    when (val type = obj.optString("type")) {
                        "clip_text" -> {
                            val id = obj.optString("id")
                            val hash = obj.optString("hash")
                            val origin = obj.optString("origin")
                            val content = obj.optString("text")
                            if (content.length <= MAX_TEXT_BYTES) {
                                onText(id, hash, origin, content)
                                sendAck(webSocket, id)
                            }
                        }

                        "clip_image" -> {
                            val id = obj.optString("id")
                            val hash = obj.optString("hash")
                            val origin = obj.optString("origin")
                            val b64 = obj.optString("data_b64")
                                .ifEmpty { obj.optString("data") }
                                .ifEmpty { obj.optString("png") }
                                .ifEmpty { obj.optString("image") }

                            if (b64.isNotEmpty() && b64.length <= MAX_IMAGE_B64_LEN) {
                                val png = Base64.decode(b64, Base64.DEFAULT)
                                if (png.size <= MAX_IMAGE_BYTES) {
                                    val w = obj.optInt("width", obj.optInt("w", 0))
                                    val h = obj.optInt("height", obj.optInt("h", 0))
                                    onImage(id, hash, origin, png, w, h)
                                    sendAck(webSocket, id)
                                }
                            }
                        }

                        "ping" -> {
                            val pong = JSONObject().apply {
                                put("type", "pong")
                                put("ts", System.currentTimeMillis() / 1000)
                            }
                            runCatching { webSocket.send(pong.toString()) }
                        }

                        "pong" -> Unit

                        "file_offer" -> {
                            val id = obj.optString("id")
                            val name = obj.optString("text")
                            val sha = obj.optString("hash")
                            val size = obj.optLong("size", 0L)
                            val origin = obj.optString("origin")
                            if (id.isNotEmpty() && name.isNotEmpty()) {
                                onFileOffer(id, name, size, sha, origin)
                            }
                        }

                        else -> {
                            // Ignore unknown message types.
                        }
                    }
                } catch (_: Exception) {
                    // Ignore malformed message.
                }
            }

            override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                runCatching { webSocket.close(1000, null) }
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                if (webSocket !== this@SyncWebSocketClient.webSocket) return
                this@SyncWebSocketClient.webSocket = null
                pingJob?.cancel()
                pingJob = null
                _state.value = State.DISCONNECTED
                closedCallback(reason.ifEmpty { "closed($code)" })
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                if (webSocket !== this@SyncWebSocketClient.webSocket) return
                lastFailureCode = response?.code ?: 0
                this@SyncWebSocketClient.webSocket = null
                pingJob?.cancel()
                pingJob = null
                _state.value = State.DISCONNECTED
                closedCallback(t.message ?: "connection failed")
            }
        }

        try {
            val ws = client.newWebSocket(request, listener)
            webSocket = ws
        } catch (t: Throwable) {
            _state.value = State.DISCONNECTED
            closedCallback(t.message ?: "connect failed")
        }
    }

    fun sendText(deviceId: String, hash: String, text: String): Boolean {
        val ws = webSocket ?: return false
        if (_state.value != State.CONNECTED) return false
        return try {
            val obj = JSONObject().apply {
                put("type", "clip_text")
                put("id", hash)
                put("origin", deviceId)
                put("hash", hash)
                put("text", text)
            }
            ws.send(obj.toString())
        } catch (_: Exception) {
            false
        }
    }

    fun sendImage(deviceId: String, hash: String, png: ByteArray, w: Int, h: Int): Boolean {
        val ws = webSocket ?: return false
        if (_state.value != State.CONNECTED) return false
        return try {
            val obj = JSONObject().apply {
                put("type", "clip_image")
                put("id", hash)
                put("origin", deviceId)
                put("hash", hash)
                put("mime", "image/png")
                put("data_b64", Base64.encodeToString(png, Base64.NO_WRAP))
                put("width", w)
                put("height", h)
            }
            ws.send(obj.toString())
        } catch (_: Exception) {
            false
        }
    }

    fun disconnect() {
        pingJob?.cancel()
        pingJob = null

        val ws = webSocket
        webSocket = null
        ws?.let { runCatching { it.close(1000, "client disconnect") } }

        val oldClient = pinnedClient
        pinnedClient = null
        releaseClient(oldClient)

        _state.value = State.DISCONNECTED
    }

    fun trimIdleResources() {
        runCatching { pinnedClient?.connectionPool?.evictAll() }
    }

    private fun releaseClient(c: OkHttpClient?) {
        if (c == null) return
        runCatching { c.connectionPool.evictAll() }
        runCatching { c.dispatcher.executorService.shutdown() }
    }

    private fun startPing(ws: WebSocket, closedCallback: (String) -> Unit) {
        pingJob?.cancel()
        pingJob = scope.launch {
            while (isActive) {
                delay(PING_INTERVAL_MS)

                if (this@SyncWebSocketClient.webSocket !== ws) return@launch

                val now = System.currentTimeMillis()
                if (now - lastActivity > SILENCE_TIMEOUT_MS) {
                    this@SyncWebSocketClient.webSocket = null
                    runCatching { ws.cancel() }
                    _state.value = State.DISCONNECTED
                    closedCallback("ping timeout")
                    return@launch
                }

                val ping = JSONObject().apply {
                    put("type", "ping")
                    put("ts", now / 1000)
                }.toString()

                if (!runCatching { ws.send(ping) }.getOrDefault(false)) {
                    this@SyncWebSocketClient.webSocket = null
                    runCatching { ws.cancel() }
                    _state.value = State.DISCONNECTED
                    closedCallback("ping send failed")
                    return@launch
                }
            }
        }
    }

    private fun sendAck(ws: WebSocket, id: String) {
        if (id.isEmpty()) return
        runCatching {
            val ack = JSONObject().apply {
                put("type", "ack")
                put("id", id)
            }.toString()
            ws.send(ack)
        }
    }

    private companion object {
        // 与 PC 端 25s Ping / 65s 读超时对齐，后台唤醒频率下降 60%。
        const val PING_INTERVAL_MS = 25_000L
        const val SILENCE_TIMEOUT_MS = 60_000L
        const val MAX_TEXT_BYTES = 2 * 1024 * 1024
        const val MAX_IMAGE_BYTES = 15 * 1024 * 1024
        const val MAX_IMAGE_B64_LEN = 20 * 1024 * 1024
    }
}
