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
	"reflect"
	"strconv"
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
	wsReadDeadline   = 25 * time.Second
	wsPingPeriod     = 10 * time.Second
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

	OnRemoteClip   func(item history.Item)
	OnFileReceived func(rec history.FileRecord)
	OnStatusChange func(connectedCount int, peerName string)

	mu             sync.Mutex
	fileMu         sync.Mutex
	outboundMu     sync.Mutex
	outboundOffers map[string]*outboundOffer
	uploadSem      chan struct{}
	pendingWS  int
	clients    map[*wsClient]struct{}
	httpServer *http.Server
	stopCh     chan struct{}
	stopOnce   sync.Once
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

	if !s.isPairingActive() {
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
	if idHash == "" {
		idHash = sha256Hex([]byte(deviceID))
	}
	if deviceName == "" {
		deviceName = deviceID
	}

	key, ok := s.consumePairing(pairToken, pairCode, deviceID, deviceName)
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

	// Atomically reserve a connection slot to avoid concurrent upgrade races beyond 8 clients.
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
		s.markApplied(hash)
		item := history.Item{
			ID:        fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d", hash, time.Now().UnixNano()))))[:16],
			Type:      "text",
			Hash:      hash,
			Origin:    origin,
			Text:      msg.Text,
			Timestamp: ts,
		}
		s.addHistory(item)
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
		s.markApplied(hash)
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
		s.addHistory(item)
		if s.OnRemoteClip != nil {
			s.OnRemoteClip(item)
		}
		s.sendAck(c, msg.ID, hash)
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

	v := reflect.ValueOf(item)
	typ := fieldString(v, "Type", "Kind")
	text := fieldString(v, "Text")
	img := fieldBytes(v, "ImagePNG", "PNG", "Image", "Data")

	msg := WSMessage{
		ID:     fieldString(v, "ID", "Id"),
		Hash:   fieldString(v, "Hash"),
		Origin: fieldString(v, "Origin", "Source"),
		Width:  fieldInt(v, "Width"),
		Height: fieldInt(v, "Height"),
		TS:     fieldInt64(v, "TS", "Timestamp", "Time"),
	}

	isImage := strings.Contains(strings.ToLower(typ), "image") || len(img) > 0
	if isImage {
		if len(img) == 0 {
			if b64 := fieldString(v, "DataB64", "Data"); b64 != "" {
				if decoded, err := decodeBase64(b64); err == nil {
					img = decoded
				}
			}
		}
		msg.Type = "clip_image"
		msg.Mime = "image/png"
		msg.DataB64 = base64.StdEncoding.EncodeToString(img)
		if msg.Hash == "" {
			msg.Hash = sha256Hex(img)
		}
	} else {
		msg.Type = "clip_text"
		msg.Text = text
		if msg.Hash == "" {
			msg.Hash = sha256Hex([]byte(text))
		}
	}

	if msg.TS == 0 {
		msg.TS = time.Now().Unix()
	}
	if msg.ID == "" {
		msg.ID = msg.Hash
	}

	s.mu.Lock()
	clients := make([]*wsClient, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()

	for _, c := range clients {
		if err := c.writeJSON(msg); err != nil {
			_ = c.conn.Close()
		}
	}
}

func (s *Server) configSnapshot() reflect.Value {
	if s.cfg == nil {
		return reflect.Value{}
	}
	if out, ok := callMethod(s.cfg, []string{"Get"}); ok && len(out) > 0 {
		return out[0]
	}
	return reflect.ValueOf(s.cfg)
}

func (s *Server) pcName() string {
	snap := s.configSnapshot()
	name := fieldString(snap, "PCName", "Name")
	if name == "" {
		name = "ClipBridge"
	}
	return name
}

func (s *Server) wsPort() int {
	snap := s.configSnapshot()
	port := fieldInt(snap, "WSPort", "Port")
	if port == 0 {
		port = 8443
	}
	return port
}

func (s *Server) isPaused() bool {
	if s.cfg == nil {
		return false
	}
	if out, ok := callMethod(s.cfg, []string{"IsPaused"}); ok {
		return resultBool(out)
	}
	snap := s.configSnapshot()
	if f, ok := fieldByNames(snap, "Paused", "IsPaused"); ok {
		f = derefValue(f)
		if f.IsValid() && f.Kind() == reflect.Bool {
			return f.Bool()
		}
	}
	return false
}

func (s *Server) isPairingActive() bool {
	if s.authMgr == nil {
		return false
	}
	if out, ok := callMethod(s.authMgr, []string{"IsPairingActive", "PairingActive"}); ok {
		return resultBool(out)
	}
	if f, ok := fieldByNames(reflect.ValueOf(s.authMgr), "PairingActive", "Active"); ok {
		f = derefValue(f)
		if f.IsValid() && f.Kind() == reflect.Bool {
			return f.Bool()
		}
	}
	return false
}

func (s *Server) consumePairing(token, code, deviceID, deviceName string) (string, bool) {
	if s.authMgr == nil {
		return "", false
	}
	candidates := [][]interface{}{
		{token, code},
		{token, code, deviceID},
		{deviceID, token, code},
		{token, code, deviceID, deviceName},
	}
	for _, args := range candidates {
		out, ok := callMethod(s.authMgr, []string{"ConsumePairing"}, args...)
		if !ok {
			continue
		}
		return parsePairOutput(out)
	}
	return "", false
}

func (s *Server) getPairedDevice(devID string) (reflect.Value, bool) {
	if s.cfg == nil {
		return reflect.Value{}, false
	}
	names := []string{"GetPairedDevice", "GetDevice", "FindDeviceByID", "FindDevice", "LookupDevice", "GetPaired"}
	for _, name := range names {
		m, ok := methodByName(s.cfg, name)
		if !ok {
			continue
		}
		mt := m.Type()
		if mt.NumIn() != 1 {
			continue
		}
		arg, ok := convertArg(devID, mt.In(0))
		if !ok {
			continue
		}
		out := m.Call([]reflect.Value{arg})
		if len(out) == 0 {
			return reflect.Value{}, false
		}
		okFlag := true
		if len(out) > 1 {
			okFlag = resultSuccess(out[1:])
		}
		if !okFlag || isZeroOrNil(out[0]) {
			return reflect.Value{}, false
		}
		return out[0], true
	}

	snap := s.configSnapshot()
	for _, fname := range []string{"PairedDevices", "Devices"} {
		f, ok := fieldByNames(snap, fname)
		if !ok {
			continue
		}
		f = derefValue(f)
		if !f.IsValid() || f.Kind() != reflect.Slice {
			continue
		}
		for i := 0; i < f.Len(); i++ {
			e := f.Index(i)
			if fieldString(e, "DeviceID", "ID", "DeviceId") == devID {
				return e, true
			}
		}
	}
	return reflect.Value{}, false
}

func (s *Server) verifyWSAuth(devID, tsStr, nonce, sig string, dev reflect.Value) bool {
	if s.authMgr == nil {
		return false
	}
	sharedKey := fieldString(dev, "SharedKey", "Key", "Secret")
	tsInt, _ := strconv.ParseInt(tsStr, 10, 64)

	candidates := [][]interface{}{
		{devID, tsStr, nonce, sig, sharedKey},
		{devID, tsInt, nonce, sig, sharedKey},
		{devID, tsStr, nonce, sig, dev},
		{devID, tsInt, nonce, sig, dev},
		{devID, nonce, tsStr, sig, sharedKey},
		{devID, nonce, tsInt, sig, sharedKey},
		{devID, tsStr, nonce, sig},
		{devID, tsInt, nonce, sig},
		{tsStr, nonce, sig, sharedKey},
		{tsInt, nonce, sig, sharedKey},
		{sharedKey, devID, tsStr, nonce, sig},
		{sharedKey, devID, tsInt, nonce, sig},
		{dev, devID, tsStr, nonce, sig},
		{dev, tsStr, nonce, sig},
	}

	for _, args := range candidates {
		out, ok := callMethod(s.authMgr, []string{"VerifyWSAuth"}, args...)
		if !ok {
			continue
		}
		return resultSuccess(out)
	}
	return false
}

func (s *Server) savePairedDevice(devID, name, idHash, key string) {
	if s.cfg == nil {
		return
	}
	now := time.Now().Unix()
	names := []string{
		"AddPairedDevice", "SavePairedDevice", "PutPairedDevice",
		"UpsertPairedDevice", "PairDevice", "AddDevice", "SaveDevice",
	}

	for _, name := range names {
		m, ok := methodByName(s.cfg, name)
		if !ok {
			continue
		}
		mt := m.Type()

		if mt.NumIn() == 1 {
			if dv, ok := buildDeviceValue(mt.In(0), devID, name, idHash, key, now); ok {
				m.Call([]reflect.Value{dv})
				s.trySaveConfig()
				return
			}
		}

		seqs := [][]interface{}{
			{devID, name, idHash, key, now},
			{devID, idHash, key, name, now},
			{devID, name, key, idHash, now},
			{devID, key},
			{devID, name, key},
		}
		for _, seq := range seqs {
			if len(seq) != mt.NumIn() {
				continue
			}
			in := make([]reflect.Value, len(seq))
			good := true
			for i, a := range seq {
				cv, ok := convertArg(a, mt.In(i))
				if !ok {
					good = false
					break
				}
				in[i] = cv
			}
			if good {
				m.Call(in)
				s.trySaveConfig()
				return
			}
		}
	}

	s.appendDeviceToSlice(devID, name, idHash, key, now)
	s.trySaveConfig()
}

func (s *Server) trySaveConfig() {
	if s.cfg == nil {
		return
	}
	_, _ = callMethod(s.cfg, []string{"Save", "Persist", "Flush", "Write"})
}

func (s *Server) appendDeviceToSlice(devID, name, idHash, key string, now int64) {
	rv := reflect.ValueOf(s.cfg)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return
	}
	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return
	}

	for _, fname := range []string{"PairedDevices", "Devices"} {
		f := elem.FieldByName(fname)
		if !f.IsValid() || !f.CanSet() || f.Kind() != reflect.Slice {
			continue
		}
		et := f.Type().Elem()
		if et.Kind() == reflect.Ptr {
			if et.Elem().Kind() != reflect.Struct {
				continue
			}
			nv := reflect.New(et.Elem())
			setDeviceFields(nv.Elem(), devID, name, idHash, key, now)
			f.Set(reflect.Append(f, nv))
			return
		}
		if et.Kind() == reflect.Struct {
			nv := reflect.New(et).Elem()
			setDeviceFields(nv, devID, name, idHash, key, now)
			f.Set(reflect.Append(f, nv))
			return
		}
	}
}

func (s *Server) markApplied(hash string) {
	if s.echo == nil || hash == "" {
		return
	}
	for _, name := range []string{"MarkApplied", "Mark", "Record", "Add"} {
		if _, ok := callMethod(s.echo, []string{name}, hash); ok {
			return
		}
	}
}

func (s *Server) addHistory(item history.Item) {
	if s.hist == nil {
		return
	}
	for _, name := range []string{"Add", "Push", "Append", "Insert", "Put"} {
		if _, ok := callMethod(s.hist, []string{name}, item); ok {
			return
		}
	}
}

func makeHistoryItem(typ, text string, img []byte, width, height int, hash, origin string, ts int64) history.Item {
	var item history.Item
	v := reflect.ValueOf(&item).Elem()

	setField(v, []string{"Type"}, typ)
	setField(v, []string{"Text"}, text)
	setField(v, []string{"ImagePNG", "PNG", "Image", "Data"}, img)
	setField(v, []string{"Width"}, width)
	setField(v, []string{"Height"}, height)
	setField(v, []string{"Hash"}, hash)
	setField(v, []string{"Origin", "Source"}, origin)
	setField(v, []string{"TS", "Timestamp", "Time"}, ts)
	return item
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

func validatePNG(raw []byte) bool {
	fn := reflect.ValueOf(history.ValidatePNG)
	if !fn.IsValid() || fn.Kind() != reflect.Func {
		return false
	}
	ft := fn.Type()
	if ft.NumIn() != 1 {
		return false
	}
	arg, ok := convertArg(raw, ft.In(0))
	if !ok {
		return false
	}
	out := fn.Call([]reflect.Value{arg})
	return resultSuccess(out)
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

var errorType = reflect.TypeOf((*error)(nil)).Elem()

func callMethod(obj interface{}, names []string, args ...interface{}) ([]reflect.Value, bool) {
	for _, name := range names {
		m, ok := methodByName(obj, name)
		if !ok {
			continue
		}
		mt := m.Type()
		if mt.NumIn() != len(args) {
			continue
		}
		in := make([]reflect.Value, len(args))
		good := true
		for i, a := range args {
			cv, ok := convertArg(a, mt.In(i))
			if !ok {
				good = false
				break
			}
			in[i] = cv
		}
		if !good {
			continue
		}
		return m.Call(in), true
	}
	return nil, false
}

func methodByName(obj interface{}, name string) (reflect.Value, bool) {
	if obj == nil {
		return reflect.Value{}, false
	}
	rv := reflect.ValueOf(obj)
	if !rv.IsValid() {
		return reflect.Value{}, false
	}
	m := rv.MethodByName(name)
	if m.IsValid() {
		return m, true
	}
	return reflect.Value{}, false
}

func convertArg(a interface{}, t reflect.Type) (reflect.Value, bool) {
	if a == nil {
		return reflect.Zero(t), true
	}

	var rv reflect.Value
	if av, ok := a.(reflect.Value); ok {
		rv = av
		if !rv.IsValid() {
			return reflect.Zero(t), true
		}
	} else {
		rv = reflect.ValueOf(a)
	}

	if rv.Kind() == reflect.Interface && !rv.IsNil() {
		rv = rv.Elem()
	}

	if rv.Type().AssignableTo(t) {
		return rv, true
	}
	if rv.Kind() == reflect.Ptr && !rv.IsNil() && rv.Elem().Type().AssignableTo(t) {
		return rv.Elem(), true
	}
	if t.Kind() == reflect.Ptr && rv.Type().AssignableTo(t.Elem()) {
		p := reflect.New(t.Elem())
		p.Elem().Set(rv)
		return p, true
	}
	if t.Kind() == reflect.Interface && t.NumMethod() == 0 {
		return rv, true
	}
	if t.Kind() == reflect.Interface && rv.Type().Implements(t) {
		return rv, true
	}

	if t.Kind() == reflect.String && rv.Kind() != reflect.String {
		if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
			return reflect.ValueOf(string(rv.Bytes())).Convert(t), true
		}
		return reflect.Value{}, false
	}

	if rv.Type().ConvertibleTo(t) {
		return rv.Convert(t), true
	}

	return reflect.Value{}, false
}

func resultSuccess(out []reflect.Value) bool {
	ok := true
	for _, r := range out {
		if !r.IsValid() {
			continue
		}
		if isErrorValue(r) {
			if !isNilValue(r) {
				return false
			}
			continue
		}
		if r.Kind() == reflect.Bool {
			ok = ok && r.Bool()
		}
	}
	return ok
}

func resultBool(out []reflect.Value) bool {
	for _, r := range out {
		if !r.IsValid() {
			continue
		}
		if isErrorValue(r) {
			if !isNilValue(r) {
				return false
			}
			continue
		}
		if r.Kind() == reflect.Bool {
			return r.Bool()
		}
	}
	return false
}

func parsePairOutput(out []reflect.Value) (string, bool) {
	key := ""
	ok := true
	for _, r := range out {
		if !r.IsValid() {
			continue
		}
		if isErrorValue(r) {
			if !isNilValue(r) {
				return "", false
			}
			continue
		}
		if r.Kind() == reflect.Bool {
			if !r.Bool() {
				ok = false
			}
			continue
		}
		if r.Kind() == reflect.String {
			if key == "" {
				key = r.String()
			}
			continue
		}
		if r.Kind() == reflect.Slice && r.Type().Elem().Kind() == reflect.Uint8 {
			if key == "" {
				key = string(r.Bytes())
			}
			continue
		}
		base := derefValue(r)
		if base.IsValid() && base.Kind() == reflect.Struct {
			if f, found := fieldByNames(base, "SharedKey", "Key", "Secret"); found {
				if s := valueToString(f); s != "" {
					key = s
				}
			}
		}
	}
	if key == "" {
		ok = false
	}
	return key, ok
}

func isErrorValue(r reflect.Value) bool {
	if !r.IsValid() {
		return false
	}
	t := r.Type()
	if t.Implements(errorType) {
		return true
	}
	if t.Kind() == reflect.Ptr && t.Elem().Implements(errorType) {
		return true
	}
	return false
}

func isNilValue(r reflect.Value) bool {
	if !r.IsValid() {
		return true
	}
	switch r.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return r.IsNil()
	}
	return false
}

func isZeroOrNil(v reflect.Value) bool {
	if !v.IsValid() {
		return true
	}
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

func derefValue(v reflect.Value) reflect.Value {
	for v.IsValid() && (v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

func fieldByNames(v reflect.Value, names ...string) (reflect.Value, bool) {
	v = derefValue(v)
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	for _, name := range names {
		f := v.FieldByName(name)
		if f.IsValid() && f.CanInterface() {
			return f, true
		}
	}
	t := v.Type()
	for _, name := range names {
		for i := 0; i < t.NumField(); i++ {
			sf := t.Field(i)
			if strings.EqualFold(sf.Name, name) && v.Field(i).CanInterface() {
				return v.Field(i), true
			}
		}
	}
	return reflect.Value{}, false
}

func fieldString(v reflect.Value, names ...string) string {
	f, ok := fieldByNames(v, names...)
	if !ok {
		return ""
	}
	return valueToString(f)
}

func valueToString(v reflect.Value) string {
	v = derefValue(v)
	if !v.IsValid() {
		return ""
	}
	switch v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return string(v.Bytes())
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'f', -1, 64)
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	}
	return ""
}

func fieldInt(v reflect.Value, names ...string) int {
	f, ok := fieldByNames(v, names...)
	if !ok {
		return 0
	}
	f = derefValue(f)
	if !f.IsValid() {
		return 0
	}
	switch f.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return int(f.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int(f.Uint())
	case reflect.Float32, reflect.Float64:
		return int(f.Float())
	case reflect.String:
		n, _ := strconv.Atoi(f.String())
		return n
	}
	return 0
}

func fieldInt64(v reflect.Value, names ...string) int64 {
	f, ok := fieldByNames(v, names...)
	if !ok {
		return 0
	}
	f = derefValue(f)
	if !f.IsValid() {
		return 0
	}
	switch f.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return f.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int64(f.Uint())
	case reflect.Float32, reflect.Float64:
		return int64(f.Float())
	case reflect.String:
		n, _ := strconv.ParseInt(f.String(), 10, 64)
		return n
	}
	return 0
}

func fieldBytes(v reflect.Value, names ...string) []byte {
	f, ok := fieldByNames(v, names...)
	if !ok {
		return nil
	}
	f = derefValue(f)
	if !f.IsValid() {
		return nil
	}
	switch f.Kind() {
	case reflect.Slice:
		if f.Type().Elem().Kind() == reflect.Uint8 {
			b := make([]byte, f.Len())
			reflect.Copy(reflect.ValueOf(b), f)
			return b
		}
	case reflect.Array:
		if f.Type().Elem().Kind() == reflect.Uint8 {
			b := make([]byte, f.Len())
			for i := 0; i < f.Len(); i++ {
				b[i] = byte(f.Index(i).Uint())
			}
			return b
		}
	case reflect.String:
		return []byte(f.String())
	}
	return nil
}

func setField(structVal reflect.Value, names []string, val interface{}) {
	if !structVal.IsValid() || structVal.Kind() != reflect.Struct {
		return
	}
	for _, name := range names {
		f := structVal.FieldByName(name)
		if !f.IsValid() || !f.CanSet() {
			continue
		}
		if cv, ok := convertToField(val, f.Type()); ok {
			f.Set(cv)
		}
		return
	}

	t := structVal.Type()
	for _, name := range names {
		for i := 0; i < t.NumField(); i++ {
			sf := t.Field(i)
			if strings.EqualFold(sf.Name, name) {
				f := structVal.Field(i)
				if f.CanSet() {
					if cv, ok := convertToField(val, f.Type()); ok {
						f.Set(cv)
					}
				}
				return
			}
		}
	}
}

func convertToField(val interface{}, t reflect.Type) (reflect.Value, bool) {
	if t == reflect.TypeOf(time.Time{}) {
		if n, ok := val.(int64); ok {
			return reflect.ValueOf(time.Unix(n, 0)), true
		}
		if rv, ok := val.(reflect.Value); ok && rv.IsValid() {
			if rv.Kind() == reflect.Int64 {
				return reflect.ValueOf(time.Unix(rv.Int(), 0)), true
			}
		}
	}
	return convertArg(val, t)
}

func setDeviceFields(v reflect.Value, devID, name, idHash, key string, now int64) {
	setField(v, []string{"DeviceID", "ID", "DeviceId", "Id"}, devID)
	setField(v, []string{"DeviceName", "Name"}, name)
	setField(v, []string{"IDHash", "DeviceIDHash", "IdHash"}, idHash)
	setField(v, []string{"SharedKey", "Key", "Secret"}, key)
	setField(v, []string{"PairedAt", "Paired", "CreatedAt", "Timestamp"}, now)
}

func buildDeviceValue(t reflect.Type, devID, name, idHash, key string, now int64) (reflect.Value, bool) {
	if t.Kind() == reflect.Interface && t.NumMethod() == 0 {
		m := map[string]interface{}{
			"device_id":   devID,
			"device_name": name,
			"id_hash":     idHash,
			"shared_key":  key,
			"paired_at":   now,
		}
		return reflect.ValueOf(m), true
	}

	ptr := false
	base := t
	if t.Kind() == reflect.Ptr {
		ptr = true
		base = t.Elem()
	}
	if base.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}

	v := reflect.New(base).Elem()
	setDeviceFields(v, devID, name, idHash, key, now)
	if ptr {
		return v.Addr(), true
	}
	return v, true
}
