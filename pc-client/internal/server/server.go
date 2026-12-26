package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"clipbridge/internal/auth"
	"clipbridge/internal/config"
	"clipbridge/internal/history"
)

const (
	wsReadLimit      = 22 * 1024 * 1024
	wsReadDeadline   = 65 * time.Second
	wsPingPeriod     = 25 * time.Second
	wsWriteDeadline  = 10 * time.Second
	maxImagePNGBytes = 15 * 1024 * 1024
	maxPairBodyBytes = 4 * 1024
)

type WSMessage struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Hash    string `json:"hash,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Text    string `json:"text,omitempty"`
	Mime    string `json:"mime,omitempty"`
	DataB64 string `json:"data_b64,omitempty"`
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
	Size    int64  `json:"size,omitempty"`
	TS      int64  `json:"ts,omitempty"`
}

type wsClient struct {
	conn       *websocket.Conn
	deviceID   string
	deviceName string
	writeMu    sync.Mutex
}

func (c *wsClient) writeJSON(msg WSMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteDeadline))
	return c.conn.WriteMessage(websocket.TextMessage, data)
}

func (c *wsClient) writeControl(messageType int, data []byte, deadline time.Time) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteControl(messageType, data, deadline)
}

type Server struct {
	cfg     *config.Store
	authMgr *auth.Manager
	hist    *history.Ring
	echo    *history.EchoGuard
	tlsCert tls.Certificate
	certFP  string

	OnRemoteClip     func(item history.Item)
	OnFileReceived   func(rec history.FileRecord)
	OnStatusChange   func(connectedCount int, peerName string)
	OnMemoryActivity func()

	mu             sync.Mutex
	fileMu         sync.Mutex
	outboundMu     sync.Mutex
	outboundOffers map[string]*outboundOffer
	uploadSem      chan struct{}
	pendingWS      int
	clients        map[*wsClient]struct{}
	httpServer     *http.Server
	stopCh         chan struct{}
	stopOnce       sync.Once
}

func NewServer(cfg *config.Store, authMgr *auth.Manager, hist *history.Ring, echo *history.EchoGuard, tlsCert tls.Certificate, certFP string) *Server {
	return &Server{
		cfg:       cfg,
		authMgr:   authMgr,
		hist:      hist,
		echo:      echo,
		tlsCert:   tlsCert,
		certFP:    certFP,
		uploadSem: make(chan struct{}, 4),
		clients:   make(map[*wsClient]struct{}),
		stopCh:    make(chan struct{}),
	}
}

func (s *Server) notifyMemoryActivity() {
	if s.OnMemoryActivity != nil {
		s.OnMemoryActivity()
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/pair", s.handlePair)
	mux.HandleFunc("/api/file/upload", s.handleFileUpload)
	mux.HandleFunc("/api/file/download", s.handleFileDownload)
	mux.HandleFunc("/ws", s.handleWS)
	return mux
}

func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.httpServer != nil {
		s.mu.Unlock()
		return fmt.Errorf("server already started")
	}
	port := s.wsPort()
	addr := fmt.Sprintf(":%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{s.tlsCert},
		MinVersion:   tls.VersionTLS13,
	}
	tlsLn := tls.NewListener(ln, tlsCfg)
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	s.httpServer = srv
	s.mu.Unlock()

	go func() {
		_ = srv.Serve(tlsLn)
	}()

	go func() {
		select {
		case <-ctx.Done():
			_ = s.Stop()
		case <-s.stopCh:
		}
	}()

	return nil
}

func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		s.cleanupOutboundOffers()
		close(s.stopCh)
	})

	s.mu.Lock()
	srv := s.httpServer
	s.httpServer = nil
	clients := make([]*wsClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.clients = make(map[*wsClient]struct{})
	s.mu.Unlock()

	var err error
	if srv != nil {
		err = srv.Close()
	}
	for _, c := range clients {
		_ = c.conn.Close()
	}
	return err
}

func (s *Server) ConnectedPeers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.clients))
	for c := range s.clients {
		name := c.deviceName
		if name == "" {
			name = c.deviceID
		}
		out = append(out, name)
	}
	return out
}

// DisconnectDevice immediately closes all active WebSocket connections for deviceID.
func (s *Server) DisconnectDevice(deviceID string) {
	if deviceID == "" {
		return
	}
	s.mu.Lock()
	var targets []*wsClient
	for c := range s.clients {
		if c.deviceID == deviceID {
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()
	for _, c := range targets {
		_ = c.conn.Close()
	}
}

func (s *Server) addClient(c *wsClient) int {
	s.mu.Lock()
	if s.clients == nil {
		s.clients = make(map[*wsClient]struct{})
	}
	s.clients[c] = struct{}{}
	if s.pendingWS > 0 {
		s.pendingWS--
	}
	n := len(s.clients)
	s.mu.Unlock()
	return n
}

func (s *Server) removeClient(c *wsClient) (int, bool) {
	s.mu.Lock()
	_, existed := s.clients[c]
	if existed {
		delete(s.clients, c)
	}
	n := len(s.clients)
	s.mu.Unlock()
	return n, existed
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPairBodyBytes))
	if err != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}

	if s.authMgr == nil || !s.authMgr.IsPairingActive() {
		http.Error(w, "pairing disabled", http.StatusForbidden)
		return
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	pairToken := getJSONString(raw, "pair_token", "pairToken", "token", "PairToken")
	pairCode := getJSONString(raw, "pair_code", "pairCode", "code", "PairCode")
	deviceID := getJSONString(raw, "device_id", "deviceId", "deviceID", "DeviceID")
	deviceName := getJSONString(raw, "device_name", "deviceName", "name", "DeviceName")
	idHash := getJSONString(raw, "device_id_hash", "deviceIdHash", "id_hash", "DeviceIDHash")

	if pairToken == "" && pairCode == "" {
		http.Error(w, "invalid pairing request", http.StatusForbidden)
		return
	}
	if deviceID == "" {
		deviceID = idHash
	}
	if deviceID == "" {
		http.Error(w, "missing device id", http.StatusBadRequest)
		return
	}
	if deviceName == "" {
		deviceName = deviceID
	}

	key, ok := s.authMgr.ConsumePairing(pairToken, pairCode)
	if !ok || key == "" {
		http.Error(w, "invalid pairing", http.StatusForbidden)
		return
	}

	if err := s.cfg.AddPairedDevice(config.PairedDevice{
		DeviceID:  deviceID,
		Name:      deviceName,
		SharedKey: key,
		PairedAt:  time.Now().Unix(),
	}); err != nil {
		http.Error(w, "failed to persist pairing", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		SharedKey string `json:"shared_key"`
		PCName    string `json:"pc_name"`
		CertFP    string `json:"cert_fp"`
	}{
		SharedKey: key,
		PCName:    s.pcName(),
		CertFP:    s.certFP,
	})
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	devID := strings.TrimSpace(r.Header.Get("X-Device-Id"))
	ts := strings.TrimSpace(r.Header.Get("X-Timestamp"))
	nonce := strings.TrimSpace(r.Header.Get("X-Nonce"))
	sig := strings.TrimSpace(r.Header.Get("X-Signature"))

	if devID == "" || ts == "" || nonce == "" || sig == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	dev, ok := s.cfg.GetPairedDevice(devID)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := s.authMgr.VerifyWSAuth(dev.SharedKey, devID, ts, nonce, sig); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// 原子预留并发连接槽位，上限 8 台客户端。
	s.mu.Lock()
	if len(s.clients)+s.pendingWS >= 8 {
		s.mu.Unlock()
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	s.pendingWS++
	s.mu.Unlock()

	upgrader := websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin: func(*http.Request) bool {
			return true
		},
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.mu.Lock()
		if s.pendingWS > 0 {
			s.pendingWS--
		}
		s.mu.Unlock()
		return
	}

	deviceName := dev.Name
	if deviceName == "" {
		deviceName = devID
	}

	client := &wsClient{
		conn:       conn,
		deviceID:   devID,
		deviceName: deviceName,
	}

	conn.SetReadLimit(wsReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
		return nil
	})

	count := s.addClient(client)
	if s.OnStatusChange != nil {
		s.OnStatusChange(count, deviceName)
	}

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(wsPingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := client.writeControl(websocket.PingMessage, []byte{}, time.Now().Add(wsWriteDeadline)); err != nil {
					_ = conn.Close()
					return
				}
			case <-done:
				return
			case <-s.stopCh:
				return
			}
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsReadDeadline))

		var msg WSMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		s.handleWSMessage(client, &msg)
	}

	close(done)
	_ = conn.Close()

	count, existed := s.removeClient(client)
	if existed && s.OnStatusChange != nil {
		s.OnStatusChange(count, deviceName)
	}
}

func (s *Server) handleWSMessage(c *wsClient, msg *WSMessage) {
	switch msg.Type {
	case "ping":
		_ = c.writeJSON(WSMessage{
			Type: "pong",
			TS:   time.Now().Unix(),
		})

	case "clip_text":
		if int64(len(msg.Text)) > int64(history.MaxTextBytes) {
			return
		}
		if s.isPaused() {
			return
		}
		hash := history.ComputeHash("text", []byte(msg.Text))
		ts := msg.TS
		if ts == 0 {
			ts = time.Now().Unix()
		}
		origin := msg.Origin
		if origin == "" {
			origin = c.deviceName
			if origin == "" {
				origin = c.deviceID
			}
		}
		if s.echo != nil {
			s.echo.MarkApplied(hash)
		}
		item := history.Item{
			ID:        fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d", hash, time.Now().UnixNano()))))[:16],
			Type:      "text",
			Hash:      hash,
			Origin:    origin,
			Text:      msg.Text,
			Timestamp: ts,
		}
		if s.hist != nil {
			s.hist.Add(item)
		}
		if s.OnRemoteClip != nil {
			s.OnRemoteClip(item)
		}
		s.sendAck(c, msg.ID, hash)

	case "clip_image":
		raw, err := decodeBase64(msg.DataB64)
		if err != nil || len(raw) == 0 || len(raw) > maxImagePNGBytes {
			return
		}
		w, h, err := history.ValidatePNG(raw)
		if err != nil {
			return
		}
		if s.isPaused() {
			return
		}
		hash := history.ComputeHash("image", raw)
		ts := msg.TS
		if ts == 0 {
			ts = time.Now().Unix()
		}
		origin := msg.Origin
		if origin == "" {
			origin = c.deviceName
			if origin == "" {
				origin = c.deviceID
			}
		}
		if s.echo != nil {
			s.echo.MarkApplied(hash)
		}
		item := history.Item{
			ID:        fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d", hash, time.Now().UnixNano()))))[:16],
			Type:      "image",
			Hash:      hash,
			Origin:    origin,
			ImagePNG:  raw,
			Width:     w,
			Height:    h,
			Timestamp: ts,
		}
		if s.hist != nil {
			s.hist.Add(item)
		}
		if s.OnRemoteClip != nil {
			s.OnRemoteClip(item)
		}
		s.sendAck(c, msg.ID, hash)
		s.notifyMemoryActivity()
	}
}

func (s *Server) sendAck(c *wsClient, id, hash string) {
	_ = c.writeJSON(WSMessage{
		Type: "ack",
		ID:   id,
		Hash: hash,
		TS:   time.Now().Unix(),
	})
}

func (s *Server) BroadcastLocalClip(item history.Item) {
	if s.cfg == nil || s.isPaused() {
		return
	}

	s.mu.Lock()
	if len(s.clients) == 0 {
		s.mu.Unlock()
		return
	}
	clients := make([]*wsClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()

	msg := WSMessage{
		ID:     item.ID,
		Hash:   item.Hash,
		Origin: item.Origin,
		Width:  item.Width,
		Height: item.Height,
		TS:     item.Timestamp,
	}

	isImage := strings.EqualFold(item.Type, "image") || len(item.ImagePNG) > 0
	if isImage {
		msg.Type = "clip_image"
		msg.Mime = "image/png"
		msg.DataB64 = base64.StdEncoding.EncodeToString(item.ImagePNG)
		if msg.Hash == "" {
			msg.Hash = sha256Hex(item.ImagePNG)
		}
	} else {
		msg.Type = "clip_text"
		msg.Text = item.Text
		if msg.Hash == "" {
			msg.Hash = sha256Hex([]byte(item.Text))
		}
	}

	if msg.TS == 0 {
		msg.TS = time.Now().Unix()
	}
	if msg.ID == "" {
		msg.ID = msg.Hash
	}

	// 预先序列化一次，多设备广播共享字节流，避免重复 JSON/Base64 分配。
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	for _, c := range clients {
		c.writeMu.Lock()
		_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteDeadline))
		writeErr := c.conn.WriteMessage(websocket.TextMessage, data)
		c.writeMu.Unlock()
		if writeErr != nil {
			_ = c.conn.Close()
		}
	}
}

func (s *Server) pcName() string {
	if s.cfg == nil {
		return "ClipBridge"
	}
	name := s.cfg.Get().PCName
	if name == "" {
		return "ClipBridge"
	}
	return name
}

func (s *Server) wsPort() int {
	if s.cfg == nil {
		return 28474
	}
	port := s.cfg.Get().WSPort
	if port == 0 {
		return 28474
	}
	return port
}

func (s *Server) isPaused() bool {
	if s.cfg == nil {
		return false
	}
	return s.cfg.IsPaused()
}

func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty base64")
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func getJSONString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			return rawJSONToString(raw)
		}
	}
	for _, k := range keys {
		for mk, raw := range m {
			if strings.EqualFold(mk, k) {
				return rawJSONToString(raw)
			}
		}
	}
	return ""
}

func rawJSONToString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.Trim(string(raw), "\"")
}
