package server

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clipbridge/internal/auth"
	"clipbridge/internal/config"
	"clipbridge/internal/history"
)

func TestFileDownloadAuthAndStream(t *testing.T) {
	dir := t.TempDir()
	store, err := config.NewStore(dir)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	const devID = "dev-dl-1"
	const sharedKey = "super-secret-download-key-123456"
	if err := store.AddPairedDevice(config.PairedDevice{
		DeviceID:  devID,
		Name:      "TestAndroid",
		SharedKey: sharedKey,
		PairedAt:  time.Now().Unix(),
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}

	srv := NewServer(store, auth.NewManager("fp"), history.NewRing(16), &history.EchoGuard{}, tls.Certificate{}, "fp")
	defer srv.Stop()

	payload := []byte("clipbridge-pc-to-android-v2.2.0-test-payload")
	sum := sha256.Sum256(payload)
	wantSha := hex.EncodeToString(sum[:])

	if _, _, err := srv.OfferFileToDevices("demo.txt", bytes.NewReader(payload), ""); err == nil {
		t.Fatalf("expected error when no online devices")
	}

	f := filepath.Join(t.TempDir(), "sample.bin")
	if err := os.WriteFile(f, payload, 0o600); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	srv.outboundMu.Lock()
	srv.outboundOffers = map[string]*outboundOffer{
		"offer1": {
			ID:        "offer1",
			Name:      "demo.txt",
			TempPath:  f,
			Size:      int64(len(payload)),
			SHA256:    wantSha,
			ExpiresAt: time.Now().Add(time.Minute),
		},
	}
	srv.outboundMu.Unlock()

	h := srv.Handler()

	// 1. 未鉴权请求必须 401
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/file/download?id=offer1", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recUnauth.Code)
	}

	// 2. 合法 HMAC 鉴权请求应 200 并完整返回内容和 SHA256
	req := httptest.NewRequest(http.MethodGet, "/api/file/download?id=offer1", nil)
	signHeaders(req, devID, sharedKey, "dltestnonce1")

	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, req)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", recOK.Code, recOK.Body.String())
	}
	if !bytes.Equal(recOK.Body.Bytes(), payload) {
		t.Fatalf("downloaded payload mismatch")
	}
	if gotSha := recOK.Header().Get("X-File-Sha256"); gotSha != wantSha {
		t.Fatalf("expected sha %s, got %s", wantSha, gotSha)
	}
}
