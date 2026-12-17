package com.clipbridge.app.net

import android.content.Context
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import kotlinx.coroutines.*
import org.json.JSONObject
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.NetworkInterface
import java.net.SocketTimeoutException
import java.security.SecureRandom
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.coroutines.resume

data class DiscoveredPC(
    val ip: String,
    val port: Int,
    val pcName: String,
    val certFp: String,
    val pairing: Boolean
)

class LanDiscoverer(private val context: Context) {

    companion object {
        private const val UDP_PORT = 28473
        private const val SERVICE_TYPE = "_clipbridge._tcp."
        private const val MAGIC = "CLIPBRIDGE_V1"
    }

    /**
     * Runs UDP broadcast discovery and Android NSD discovery in parallel and returns
     * the first valid [DiscoveredPC] found within [timeoutMs].
     */
    suspend fun discover(
        deviceIdHash16: String,
        timeoutMs: Long = 2000L
    ): DiscoveredPC? = coroutineScope {
        val result = CompletableDeferred<DiscoveredPC?>()
        val nonce = randomNonceHex(16)

        val udpJob = launch(Dispatchers.IO) {
            val found = try {
                discoverUdp(deviceIdHash16, nonce, timeoutMs)
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                null
            }
            if (found != null) result.complete(found)
        }

        val nsdJob = launch(Dispatchers.IO) {
            val found = try {
                discoverNsd()
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                null
            }
            if (found != null) result.complete(found)
        }

        val timerJob = launch {
            delay(timeoutMs)
            result.complete(null)
        }

        try {
            result.await()
        } finally {
            udpJob.cancel()
            nsdJob.cancel()
            timerJob.cancel()
        }
    }

    private suspend fun discoverUdp(
        deviceIdHash16: String,
        nonce: String,
        timeoutMs: Long
    ): DiscoveredPC? {
        var socket: DatagramSocket? = null
        try {
            socket = DatagramSocket()
            socket.broadcast = true
            socket.soTimeout = 500

            val payload = JSONObject().apply {
                put("magic", MAGIC)
                put("type", "discover")
                put("device_id_hash", deviceIdHash16)
                put("nonce", nonce)
            }.toString().toByteArray(Charsets.UTF_8)

            val targets = collectBroadcastAddresses()
            val deadline = System.currentTimeMillis() + timeoutMs

            while (currentCoroutineContext().isActive && System.currentTimeMillis() < deadline) {
                for (addr in targets) {
                    try {
                        val packet = DatagramPacket(payload, payload.size, addr, UDP_PORT)
                        socket.send(packet)
                    } catch (_: Exception) {
                    }
                }

                val buf = ByteArray(2048)
                val recv = DatagramPacket(buf, buf.size)
                try {
                    socket.receive(recv)
                    val text = String(recv.data, 0, recv.length, Charsets.UTF_8)
                    val json = JSONObject(text)
                    if (json.optString("magic") == MAGIC &&
                        json.optString("type") == "announce" &&
                        json.optString("nonce") == nonce
                    ) {
                        val ip = json.optString("ip")
                            .ifEmpty { recv.address?.hostAddress ?: "" }
                            .substringBefore('%')
                            .trim()
                        val port = json.optInt("ws_port", json.optInt("port", 0))
                        val pcName = json.optString("pc_name")
                        val certFp = json.optString("cert_fp").trim().lowercase()
                        val pairing = json.optBoolean("pairing", false)
                        val validIp = ip.matches(Regex("^\\d{1,3}(\\.\\d{1,3}){3}$"))
                        val validFp = certFp.matches(Regex("^[0-9a-f]{64}$"))
                        if (validIp && port in 1..65535 && validFp) {
                            return DiscoveredPC(ip, port, pcName, certFp, pairing)
                        }
                    }
                } catch (_: SocketTimeoutException) {
                } catch (e: CancellationException) {
                    throw e
                } catch (_: Throwable) {
                }
            }
            return null
        } finally {
            try {
                socket?.close()
            } catch (_: Exception) {
            }
        }
    }

    private fun collectBroadcastAddresses(): List<InetAddress> {
        val out = ArrayList<InetAddress>()
        try {
            out.add(InetAddress.getByName("255.255.255.255"))
        } catch (_: Exception) {
        }
        try {
            val ifaces = NetworkInterface.getNetworkInterfaces()
            while (ifaces.hasMoreElements()) {
                val iface = ifaces.nextElement()
                if (!iface.isUp || iface.isLoopback) continue
                try {
                    for (ia in iface.interfaceAddresses) {
                        val b = ia.broadcast
                        if (b != null && out.none { it == b }) out.add(b)
                    }
                } catch (_: Exception) {
                }
            }
        } catch (_: Exception) {
        }
        return out
    }

    private suspend fun discoverNsd(): DiscoveredPC? = suspendCancellableCoroutine { cont ->
        val nsd = context.getSystemService(Context.NSD_SERVICE) as? NsdManager
        if (nsd == null) {
            if (cont.isActive) cont.resume(null)
            return@suspendCancellableCoroutine
        }

        val finished = AtomicBoolean(false)
        var listener: NsdManager.DiscoveryListener? = null

        fun finish(result: DiscoveredPC?) {
            if (!finished.compareAndSet(false, true)) return
            try {
                listener?.let { l -> nsd.stopServiceDiscovery(l) }
            } catch (_: Exception) {
            }
            if (cont.isActive) cont.resume(result)
        }

        val discoveryListener = object : NsdManager.DiscoveryListener {
            override fun onDiscoveryStarted(regType: String) {}

            override fun onServiceFound(serviceInfo: NsdServiceInfo) {
                if (finished.get()) return
                try {
                    nsd.resolveService(serviceInfo, object : NsdManager.ResolveListener {
                        override fun onResolveFailed(serviceInfo: NsdServiceInfo, errorCode: Int) {}

                        override fun onServiceResolved(resolved: NsdServiceInfo) {
                            if (finished.get()) return
                            val host = resolved.host?.hostAddress?.substringBefore('%') ?: return
                            val port = resolved.port
                            val attrs: Map<String, ByteArray>? = resolved.attributes
                            val fp = attrs?.get("fp")?.let { String(it, Charsets.UTF_8) } ?: ""
                            val pcName = resolved.serviceName ?: ""
                            val pairing = attrs?.get("pairing")?.let {
                                val v = String(it, Charsets.UTF_8)
                                v == "1" || v.equals("true", ignoreCase = true)
                            } ?: false
                            if (port > 0 && fp.isNotEmpty()) {
                                finish(DiscoveredPC(host, port, pcName, fp, pairing))
                            }
                        }
                    })
                } catch (_: Exception) {
                }
            }

            override fun onServiceLost(serviceInfo: NsdServiceInfo) {}

            override fun onDiscoveryStopped(serviceType: String) {}

            override fun onStartDiscoveryFailed(serviceType: String, errorCode: Int) {
                finish(null)
            }

            override fun onStopDiscoveryFailed(serviceType: String, errorCode: Int) {}
        }

        listener = discoveryListener

        try {
            nsd.discoverServices(SERVICE_TYPE, NsdManager.PROTOCOL_DNS_SD, discoveryListener)
        } catch (_: Exception) {
            finish(null)
        }

        cont.invokeOnCancellation {
            if (finished.compareAndSet(false, true)) {
                try {
                    listener?.let { l -> nsd.stopServiceDiscovery(l) }
                } catch (_: Exception) {
                }
            }
        }
    }

    private fun randomNonceHex(bytes: Int): String {
        val b = ByteArray(bytes)
        SecureRandom().nextBytes(b)
        val sb = StringBuilder(bytes * 2)
        for (x in b) {
            sb.append(String.format("%02x", x.toInt() and 0xFF))
        }
        return sb.toString()
    }
}
