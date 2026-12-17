# ClipBridge Protocol & Architecture Spec (v1)

## 1. Ports & Discovery
- **WSS Sync Server (PC)**: TCP `28474` (configurable, TLS 1.3 self-signed cert + SHA-256 fingerprint pinning).
- **UDP Discovery (PC & Phone)**: UDP `28473`.
  - Phone broadcasts JSON packet to `255.255.255.255:28473` (and subnet broadcast):
    `{"magic":"CLIPBRIDGE_V1","type":"discover","device_id_hash":"<sha256_hex_16>","nonce":"<16hex>"}`
  - PC responds via unicast UDP ONLY if:
    - `device_id_hash` matches a paired device's `sha256(device_id)[:16]`, OR
    - PC is currently in active 120s pairing mode (`pairing_active == true`).
  - PC unicast reply:
    `{"magic":"CLIPBRIDGE_V1","type":"announce","pc_name":"<hostname>","ws_port":28474,"cert_fp":"<sha256_hex>","nonce":"<echo_nonce>","pairing":false}`
- **mDNS Service**: `_clipbridge._tcp.local.` on port `28474`, TXT records: `v=1`, `fp=<cert_fp_prefix_16>`.

## 2. Pairing & Authentication (Fail-Closed)
- **Pairing Mode**: User clicks "配对新设备" on PC tray -> PC generates 120s-valid `pair_token` (32 hex chars) + 6-digit `pair_code` + QR payload JSON:
  `{"ip":"<lan_ip>","port":28474,"token":"<pair_token>","code":"<6digit>","fp":"<cert_fp>","name":"<pc_name>"}`
- **Pairing Endpoint**: `POST https://<pc_ip>:28474/api/pair`
  - Request: `{"pair_token":"...","pair_code":"...","device_id":"<uuid>","device_name":"Redmi"}` (either valid `pair_token` or valid `pair_code` required while pairing window is open; constant-time compare).
  - Response (200): `{"shared_key":"<64hex_32bytes>","pc_name":"...","cert_fp":"..."}`
  - Pairing window closes immediately after 1 successful pairing or 120s timeout.
  - Non-pairing mode -> returns `403 Forbidden`.
- **WebSocket Auth**: `GET wss://<pc_ip>:28474/ws`
  - Query/Header params: `X-Device-Id`, `X-Timestamp` (unix seconds, ±30s window), `X-Nonce` (16 hex, replay-checked for 60s), `X-Signature` = `HMAC-SHA256(shared_key, device_id + ":" + timestamp + ":" + nonce)`.
  - Fail-closed: unknown `device_id`, invalid signature, expired timestamp, or reused nonce -> `401 Unauthorized` before upgrade.

## 3. WebSocket Messages (JSON Frames)
- Max text payload: **2 MB** (`2 * 1024 * 1024` bytes).
- Max image payload: **15 MB** raw PNG (`15 * 1024 * 1024` bytes, ~20 MB base64).
- Frame types:
  - `{"type":"ping","ts":1700000000}` <-> `{"type":"pong","ts":1700000000}` (every 10s; timeout 25s).
  - `{"type":"clip_text","id":"<uuid>","hash":"<sha256>","origin":"<device_id>","text":"...","ts":1700000000}`
  - `{"type":"clip_image","id":"<uuid>","hash":"<sha256>","origin":"<device_id>","mime":"image/png","data_b64":"...","width":1080,"height":2400,"ts":1700000000}`
  - `{"type":"ack","id":"<uuid>"}`

## 4. Echo Suppression & Limits
- Compute `hash = sha256(type + ":" + raw_bytes)`.
- When applying remote clip locally, store `lastAppliedHash = hash`, `lastAppliedAt = now`.
- When local clipboard listener fires, if `hash == lastAppliedHash && now - lastAppliedAt < 2500ms`, ignore silently.
- History ring buffer: max **30** items (newest first), images capped at 15 MB & 8192x8192, PNG magic bytes validated before decode.
- Local PC Web UI: binds `127.0.0.1:0` (ephemeral port), requires startup random 32-byte `X-Local-Token` (or `?t=<token>` cookie set on first open), validates `Host` is `127.0.0.1:<port>` or `localhost:<port>`.
