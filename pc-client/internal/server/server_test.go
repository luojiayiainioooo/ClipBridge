package server

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"clipbridge/internal/auth"
	"clipbridge/internal/config"
	"clipbridge/internal/history"
	"github.com/gorilla/websocket"
)

func TestServerPairingAndWSSync(t *testing.T) {
	dir := t.TempDir()
	store, err := config.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, fp, err := auth.EnsureTLSCert(filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem"))
	if err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(fp)
	hist := history.NewRing(30)
	echo := &history.EchoGuard{}
	srv := NewServer(store, authMgr, hist, echo, cert, fp)

	received := make(chan history.Item, 2)
	srv.OnRemoteClip = func(it history.Item) { received <- it }

	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	client := ts.Client()

	// 1. Fail-closed: pairing when inactive -> 403
	pairBody := `{"pair_code":"123456","device_id":"dev1","device_name":"Redmi"}`
	resp, err := client.Post(ts.URL+"/api/pair", "application/json", strings.NewReader(pairBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when not pairing, got %d", resp.StatusCode)
	}

	// 2. Start pairing and pair successfully
	pInfo := authMgr.StartPairing()
	pairBody = `{"pair_code":"` + pInfo.Code + `","device_id":"dev1","device_name":"Redmi"}`
	resp, err = client.Post(ts.URL+"/api/pair", "application/json", strings.NewReader(pairBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid pairing, got %d", resp.StatusCode)
	}
	var pairResp struct {
		SharedKey string `json:"shared_key"`
		PCName    string `json:"pc_name"`
		CertFP    string `json:"cert_fp"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pairResp); err != nil {
		t.Fatal(err)
	}
	if len(pairResp.SharedKey) != 64 {
		t.Fatalf("unexpected shared_key len: %d", len(pairResp.SharedKey))
	}

	// 3. WS without auth -> 401
	wsURL := "wss" + strings.TrimPrefix(ts.URL, "https") + "/ws"
	dialer := websocket.Dialer{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	if _, r, err := dialer.Dial(wsURL, nil); err == nil || (r != nil && r.StatusCode != http.StatusUnauthorized) {
		t.Fatalf("expected 401 for unauthenticated WS, err=%v", err)
	}

	// 4. WS with valid HMAC auth
	now := time.Now().Unix()
	nonce := "1234567890abcdef"
	sig := auth.SignRequest(pairResp.SharedKey, "dev1", now, nonce)
	hdr := http.Header{}
	hdr.Set("X-Device-Id", "dev1")
	hdr.Set("X-Timestamp", strconv.FormatInt(now, 10))
	hdr.Set("X-Nonce", nonce)
	hdr.Set("X-Signature", sig)

	conn, _, err := dialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("authenticated WS dial failed: %v", err)
	}
	defer conn.Close()

	// 5. Send clip_text from phone -> PC
	textMsg := WSMessage{
		Type:   "clip_text",
		ID:     "m1",
		Hash:   history.ComputeHash("text", []byte("红米测试剪贴板")),
		Origin: "dev1",
		Text:   "红米测试剪贴板",
		TS:     now,
	}
	if err := conn.WriteJSON(textMsg); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got.Type != "text" || got.Text != "红米测试剪贴板" {
			t.Fatalf("unexpected remote text: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for remote text")
	}

	// 6. Send clip_image (2x2 PNG) from phone -> PC
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{16, 185, 129, 255})
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	imgMsg := WSMessage{
		Type:    "clip_image",
		ID:      "m2",
		Hash:    history.ComputeHash("image", buf.Bytes()),
		Origin:  "dev1",
		Mime:    "image/png",
		DataB64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		Width:   2,
		Height:  2,
		TS:      now,
	}
	if err := conn.WriteJSON(imgMsg); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if got.Type != "image" || len(got.ImagePNG) == 0 || got.Width != 2 {
			t.Fatalf("unexpected remote image: type=%s len=%d w=%d", got.Type, len(got.ImagePNG), got.Width)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for remote image")
	}
}
