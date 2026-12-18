package com.clipbridge.app.data

import android.content.ContentValues
import android.content.Context
import android.database.sqlite.SQLiteDatabase
import android.database.sqlite.SQLiteOpenHelper

class HistoryDb(context: Context) : SQLiteOpenHelper(
    context.applicationContext,
    DB_NAME,
    null,
    DB_VERSION
) {
    override fun onCreate(db: SQLiteDatabase) {
        db.execSQL(
            """
            CREATE TABLE IF NOT EXISTS $TABLE_NAME (
                id TEXT PRIMARY KEY,
                type TEXT NOT NULL,
                hash TEXT NOT NULL,
                origin TEXT NOT NULL,
                text TEXT,
                image_path TEXT,
                width INTEGER NOT NULL DEFAULT 0,
                height INTEGER NOT NULL DEFAULT 0,
                ts INTEGER NOT NULL,
                pinned INTEGER NOT NULL DEFAULT 0
            )
            """.trimIndent()
        )
        db.execSQL("CREATE INDEX IF NOT EXISTS idx_clip_ts ON $TABLE_NAME(ts DESC)")
    }

    override fun onUpgrade(db: SQLiteDatabase, oldVersion: Int, newVersion: Int) {
        if (oldVersion < 2) {
            runCatching {
                db.execSQL("ALTER TABLE $TABLE_NAME ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0")
            }
        }
    }

    fun insertIfNotLatestHash(item: HistoryItem): Boolean {
        val db = writableDatabase
        db.rawQuery("SELECT hash FROM $TABLE_NAME ORDER BY ts DESC, rowid DESC LIMIT 1", null).use { c ->
            if (c.moveToFirst() && c.getString(0) == item.hash) {
                return false
            }
        }
        val cv = ContentValues().apply {
            put("id", item.id)
            put("type", item.type)
            put("hash", item.hash)
            put("origin", item.origin)
            put("text", item.text)
            put("image_path", item.imagePath)
            put("width", item.width)
            put("height", item.height)
            put("ts", item.timestamp)
            put("pinned", if (item.pinned) 1 else 0)
        }
        db.insertWithOnConflict(TABLE_NAME, null, cv, SQLiteDatabase.CONFLICT_REPLACE)
        return true
    }

    fun search(query: String, itemType: String = "all", limit: Int = 100): List<HistoryItem> {
        val db = readableDatabase
        val safeLimit = limit.coerceIn(1, 500)
        val trimmed = query.trim()
        val whereParts = ArrayList<String>()
        val args = ArrayList<String>()
        if (itemType == "text" || itemType == "image") {
            whereParts.add("type = ?")
            args.add(itemType)
        }
        if (trimmed.isNotEmpty()) {
            val escaped = trimmed
                .replace("\\", "\\\\")
                .replace("%", "\\%")
                .replace("_", "\\_")
            val pattern = "%$escaped%"
            whereParts.add("(text LIKE ? ESCAPE '\\' OR origin LIKE ? ESCAPE '\\')")
            args.add(pattern)
            args.add(pattern)
        }
        val whereClause = if (whereParts.isEmpty()) "" else "WHERE ${whereParts.joinToString(" AND ")} "
        args.add(safeLimit.toString())
        val cursor = db.rawQuery(
            "SELECT id, type, hash, origin, text, image_path, width, height, ts, pinned FROM $TABLE_NAME ${whereClause}ORDER BY pinned DESC, ts DESC, rowid DESC LIMIT ?",
            args.toTypedArray()
        )
        val out = ArrayList<HistoryItem>()
        cursor.use { c ->
            while (c.moveToNext()) {
                out.add(
                    HistoryItem(
                        id = c.getString(0),
                        type = c.getString(1),
                        hash = c.getString(2),
                        origin = c.getString(3),
                        text = if (c.isNull(4)) null else c.getString(4),
                        imagePath = if (c.isNull(5)) null else c.getString(5),
                        width = c.getInt(6),
                        height = c.getInt(7),
                        timestamp = c.getLong(8),
                        pinned = c.getInt(9) != 0
                    )
                )
            }
        }
        return out
    }

    fun count(): Int {
        val db = readableDatabase
        db.rawQuery("SELECT COUNT(*) FROM $TABLE_NAME", null).use { c ->
            return if (c.moveToFirst()) c.getInt(0) else 0
        }
    }

    fun togglePin(id: String) {
        writableDatabase.execSQL(
            "UPDATE $TABLE_NAME SET pinned = CASE WHEN pinned = 0 THEN 1 ELSE 0 END WHERE id = ?",
            arrayOf(id)
        )
    }

    fun deleteById(id: String) {
        writableDatabase.delete(TABLE_NAME, "id = ?", arrayOf(id))
    }

    fun clearAll() {
        writableDatabase.delete(TABLE_NAME, null, null)
    }

    companion object {
        private const val DB_NAME = "clipbridge_history.db"
        private const val DB_VERSION = 2
        private const val TABLE_NAME = "clip_history"
    }
}
