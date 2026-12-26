package com.clipbridge.app.data

import android.content.Context
import android.content.SharedPreferences
import android.database.sqlite.SQLiteDatabase
import android.os.Build
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import java.security.KeyStore
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.Mac
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

class AppPrefs(context: Context) {

    private val prefs: SharedPreferences =
        context.applicationContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)

    val deviceId: String
        get() {
            prefs.getString(KEY_DEVICE_ID, null)?.takeIf { it.isNotEmpty() }?.let { return it }
            synchronized(this) {
                prefs.getString(KEY_DEVICE_ID, null)?.takeIf { it.isNotEmpty() }?.let { return it }
                val generated = UUID.randomUUID().toString()
                prefs.edit().putString(KEY_DEVICE_ID, generated).apply()
                return generated
            }
        }

    var deviceName: String
        get() = prefs.getString(KEY_DEVICE_NAME, null)?.takeIf { it.isNotEmpty() } ?: Build.MODEL
        set(value) {
            prefs.edit().putString(KEY_DEVICE_NAME, value).apply()
        }

    var sharedKey: String
        get() {
            val raw = prefs.getString(KEY_SHARED_KEY, "") ?: ""
            if (raw.isEmpty()) {
                cachedRawKey = ""
                cachedPlainKey = ""
                return ""
            }
            // 命中内存缓存直接返回，避免每次检查 isPaired 都触发 AndroidKeyStore 硬件解密与 Binder IPC。
            if (raw == cachedRawKey && cachedPlainKey.isNotEmpty()) {
                return cachedPlainKey
            }
            synchronized(keyCacheLock) {
                if (raw == cachedRawKey && cachedPlainKey.isNotEmpty()) {
                    return cachedPlainKey
                }
                if (!raw.startsWith(KS_PREFIX)) {
                    val enc = KeystoreSecretBox.encrypt(raw)
                    if (enc != raw) {
                        prefs.edit().putString(KEY_SHARED_KEY, enc).apply()
                        cachedRawKey = enc
                    } else {
                        cachedRawKey = raw
                    }
                    cachedPlainKey = raw
                    return raw
                }
                val dec = KeystoreSecretBox.decrypt(raw)
                cachedRawKey = raw
                cachedPlainKey = dec
                return dec
            }
        }
        set(value) {
            synchronized(keyCacheLock) {
                val toStore = if (value.isEmpty()) "" else KeystoreSecretBox.encrypt(value)
                prefs.edit().putString(KEY_SHARED_KEY, toStore).apply()
                cachedRawKey = toStore
                cachedPlainKey = value
            }
        }

    var pcCertFp: String
        get() = prefs.getString(KEY_PC_CERT_FP, "") ?: ""
        set(value) {
            prefs.edit().putString(KEY_PC_CERT_FP, value).apply()
        }

    var pcName: String
        get() = prefs.getString(KEY_PC_NAME, "") ?: ""
        set(value) {
            prefs.edit().putString(KEY_PC_NAME, value).apply()
        }

    var lastPcIp: String
        get() = prefs.getString(KEY_LAST_PC_IP, "") ?: ""
        set(value) {
            prefs.edit().putString(KEY_LAST_PC_IP, value).apply()
        }

    var lastPcPort: Int
        get() = prefs.getInt(KEY_LAST_PC_PORT, DEFAULT_PORT)
        set(value) {
            prefs.edit().putInt(KEY_LAST_PC_PORT, value).apply()
        }

    var paused: Boolean
        get() = prefs.getBoolean(KEY_PAUSED, false)
        set(value) {
            prefs.edit().putBoolean(KEY_PAUSED, value).apply()
        }

    var themeMode: String
        get() = prefs.getString(KEY_THEME_MODE, "auto") ?: "auto"
        set(value) {
            prefs.edit().putString(KEY_THEME_MODE, value).apply()
        }

    val isPaired: Boolean
        get() = sharedKey.isNotEmpty() && pcCertFp.isNotEmpty()

    fun clearPairing() {
        synchronized(keyCacheLock) {
            cachedRawKey = ""
            cachedPlainKey = ""
        }
        prefs.edit()
            .putString(KEY_SHARED_KEY, "")
            .putString(KEY_PC_CERT_FP, "")
            .putString(KEY_PC_NAME, "")
            .putString(KEY_LAST_PC_IP, "")
            .apply()
    }

    companion object {
        private val keyCacheLock = Any()
        @Volatile private var cachedRawKey: String = ""
        @Volatile private var cachedPlainKey: String = ""
        private const val PREFS_NAME = "clipbridge_prefs"
        private const val KS_PREFIX = "ks1:"
        private const val KEY_DEVICE_ID = "device_id"
        private const val KEY_DEVICE_NAME = "device_name"
        private const val KEY_SHARED_KEY = "shared_key"
        private const val KEY_PC_CERT_FP = "pc_cert_fp"
        private const val KEY_PC_NAME = "pc_name"
        private const val KEY_LAST_PC_IP = "last_pc_ip"
        private const val KEY_LAST_PC_PORT = "last_pc_port"
        private const val KEY_PAUSED = "paused"
        private const val KEY_THEME_MODE = "theme_mode"
        private const val DEFAULT_PORT = 28474
    }
}

private object KeystoreSecretBox {
    private const val ALIAS = "clipbridge_shared_key_aes"
    private const val PREFIX = "ks1:"

    private fun getOrCreateKey(): SecretKey {
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (ks.getKey(ALIAS, null) as? SecretKey)?.let { return it }
        val kg = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        kg.init(
            KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .build()
        )
        return kg.generateKey()
    }

    fun encrypt(plain: String): String = runCatching {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, getOrCreateKey())
        val iv = cipher.iv
        val ct = cipher.doFinal(plain.toByteArray(Charsets.UTF_8))
        val combined = ByteArray(iv.size + ct.size)
        System.arraycopy(iv, 0, combined, 0, iv.size)
        System.arraycopy(ct, 0, combined, iv.size, ct.size)
        PREFIX + Base64.encodeToString(combined, Base64.NO_WRAP)
    }.getOrDefault(plain)

    fun decrypt(stored: String): String {
        if (!stored.startsWith(PREFIX)) return stored
        return runCatching {
            val combined = Base64.decode(stored.removePrefix(PREFIX), Base64.NO_WRAP)
            if (combined.size <= 12) return ""
            val iv = combined.copyOfRange(0, 12)
            val ct = combined.copyOfRange(12, combined.size)
            val cipher = Cipher.getInstance("AES/GCM/NoPadding")
            cipher.init(Cipher.DECRYPT_MODE, getOrCreateKey(), GCMParameterSpec(128, iv))
            String(cipher.doFinal(ct), Charsets.UTF_8)
        }.getOrDefault("")
    }
}

object CryptoUtil {

    private const val HEX_CHARS = "0123456789abcdef"

    fun sha256Hex(bytes: ByteArray): String {
        val digest = MessageDigest.getInstance("SHA-256").digest(bytes)
        return toHex(digest)
    }

    fun deviceIdHash16(deviceId: String): String =
        sha256Hex(deviceId.toByteArray(Charsets.UTF_8)).substring(0, 16)

    fun hmacSha256Hex(key: String, data: String): String {
        val mac = Mac.getInstance("HmacSHA256")
        mac.init(SecretKeySpec(key.toByteArray(Charsets.UTF_8), "HmacSHA256"))
        return toHex(mac.doFinal(data.toByteArray(Charsets.UTF_8)))
    }

    fun randomNonceHex(bytes: Int = 8): String {
        val buffer = ByteArray(bytes)
        SecureRandom().nextBytes(buffer)
        return toHex(buffer)
    }

    fun clipHash(type: String, raw: ByteArray): String {
        val prefix = "$type:".toByteArray(Charsets.UTF_8)
        val combined = ByteArray(prefix.size + raw.size)
        System.arraycopy(prefix, 0, combined, 0, prefix.size)
        System.arraycopy(raw, 0, combined, prefix.size, raw.size)
        return sha256Hex(combined)
    }

    private fun toHex(bytes: ByteArray): String {
        val out = CharArray(bytes.size * 2)
        var index = 0
        for (b in bytes) {
            val v = b.toInt() and 0xFF
            out[index++] = HEX_CHARS[v ushr 4]
            out[index++] = HEX_CHARS[v and 0x0F]
        }
        return String(out)
    }
}

data class HistoryItem(
    val id: String,
    val type: String,
    val hash: String,
    val origin: String,
    val text: String? = null,
    val imagePath: String? = null,
    val width: Int = 0,
    val height: Int = 0,
    val timestamp: Long = System.currentTimeMillis(),
    val pinned: Boolean = false
)

object HistoryStore {

    private val lock = Any()
    private val buffer = ArrayDeque<HistoryItem>()
    private var db: HistoryDb? = null
    private var currentQuery: String = ""
    private var currentType: String = "all"
    private var uiObservers: Int = 0
    private val _history = MutableStateFlow<List<HistoryItem>>(emptyList())
    private val _totalCount = MutableStateFlow(0)

    val history: StateFlow<List<HistoryItem>> = _history.asStateFlow()
    val items: StateFlow<List<HistoryItem>> get() = history
    val totalCount: StateFlow<Int> = _totalCount.asStateFlow()

    fun init(context: Context, loadList: Boolean = true) {
        synchronized(lock) {
            if (db == null) {
                db = HistoryDb(context.applicationContext)
            }
            val database = db ?: return
            _totalCount.value = database.count()
            if (loadList || uiObservers > 0) {
                _history.value = database.search(currentQuery, currentType, 60)
            }
        }
    }

    fun attachUi(context: Context) {
        synchronized(lock) {
            if (db == null) {
                db = HistoryDb(context.applicationContext)
            }
            uiObservers++
            reloadLocked()
        }
    }

    fun detachUi() {
        synchronized(lock) {
            if (uiObservers > 0) uiObservers--
            if (uiObservers == 0 && db != null) {
                // 界面退到后台后释放内存中的历史列表（SQLite 全量持久化不受任何影响）。
                _history.value = emptyList()
                runCatching { SQLiteDatabase.releaseMemory() }
            }
        }
    }

    fun releaseUiCache() {
        synchronized(lock) {
            if (uiObservers == 0 && db != null) {
                _history.value = emptyList()
            }
            runCatching { SQLiteDatabase.releaseMemory() }
        }
    }

    fun add(item: HistoryItem) {
        synchronized(lock) {
            val database = db
            if (database != null) {
                if (!database.insertIfNotLatestHash(item)) return
                _totalCount.value = database.count()
                if (uiObservers > 0) {
                    _history.value = database.search(currentQuery, currentType, 60)
                }
            } else {
                if (buffer.firstOrNull()?.hash == item.hash) return
                buffer.addFirst(item)
                _totalCount.value = buffer.size
                _history.value = filterMemoryLocked()
            }
        }
    }

    fun addItem(item: HistoryItem) = add(item)

    fun setSearchQuery(query: String) {
        synchronized(lock) {
            currentQuery = query.trim()
            if (db != null) {
                reloadLocked()
            } else {
                _history.value = filterMemoryLocked()
            }
        }
    }

    fun setFilterType(type: String) {
        synchronized(lock) {
            currentType = when (type) {
                "text", "image" -> type
                else -> "all"
            }
            if (db != null) {
                reloadLocked()
            } else {
                _history.value = filterMemoryLocked()
            }
        }
    }

    fun togglePin(id: String) {
        synchronized(lock) {
            val database = db
            if (database != null) {
                database.togglePin(id)
                reloadLocked()
            }
        }
    }

    fun remove(id: String) {
        synchronized(lock) {
            val database = db
            if (database != null) {
                database.deleteById(id)
                reloadLocked()
            } else {
                val iterator = buffer.iterator()
                while (iterator.hasNext()) {
                    if (iterator.next().id == id) {
                        iterator.remove()
                        break
                    }
                }
                _totalCount.value = buffer.size
                _history.value = filterMemoryLocked()
            }
        }
    }

    fun clear() {
        synchronized(lock) {
            db?.clearAll()
            buffer.clear()
            _totalCount.value = 0
            _history.value = emptyList()
        }
    }

    fun snapshot(): List<HistoryItem> = synchronized(lock) {
        db?.search(currentQuery, currentType, 200) ?: filterMemoryLocked()
    }

    private fun reloadLocked() {
        val database = db ?: return
        _totalCount.value = database.count()
        _history.value = if (uiObservers > 0) database.search(currentQuery, currentType, 60) else emptyList()
    }

    private fun filterMemoryLocked(): List<HistoryItem> {
        val q = currentQuery.lowercase()
        return buffer.filter { item ->
            val typeOk = currentType == "all" || item.type == currentType
            val queryOk = q.isEmpty() ||
                (item.text?.lowercase()?.contains(q) == true) ||
                item.origin.lowercase().contains(q)
            typeOk && queryOk
        }
    }
}

object EchoGuard {

    private const val WINDOW_MS = 2500L

    private val applied = ConcurrentHashMap<String, Long>()

    fun markApplied(hash: String) {
        val now = System.currentTimeMillis()
        applied[hash] = now
        val iterator = applied.entries.iterator()
        while (iterator.hasNext()) {
            val entry = iterator.next()
            if (now - entry.value > WINDOW_MS) {
                iterator.remove()
            }
        }
    }

    fun shouldSuppress(hash: String): Boolean {
        val timestamp = applied[hash] ?: return false
        val elapsed = System.currentTimeMillis() - timestamp
        if (elapsed in 0..WINDOW_MS) return true
        applied.remove(hash)
        return false
    }

    fun pruneExpired() {
        val now = System.currentTimeMillis()
        val iterator = applied.entries.iterator()
        while (iterator.hasNext()) {
            val entry = iterator.next()
            if (now - entry.value > WINDOW_MS) {
                iterator.remove()
            }
        }
    }
}
