package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"clipbridge/internal/auth"
	"clipbridge/internal/config"
	"clipbridge/internal/history"
)

func signHeaders(req *http.Request, devID, key, nonce string) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(fmt.Sprintf("%s:%s:%s", devID, ts, nonce)))
	sig := hex.EncodeToString(mac.Sum(nil))
	req.Header.Set("X-Device-Id", devID)
	req.Header.Set("X-Timestamp", ts)
	req.Header.Set("X-Nonce", nonce)
	req.Header.Set("X-Signature", sig)
}

func TestSanitizeFileName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"../../Windows/System32/evil.exe", "evil.exe"},
		{`..\..\evil.bat`, "evil.bat"},
		{url.PathEscape("工作报告 2026.pdf"), "工作报告 2026.pdf"},
		{"CON.txt", "file_CON.txt"},
		{"CON.tar.gz", "file_CON.tar.gz"},
		{"nul", "file_nul"},
		{"a:b*c?d<e>f|g,h.txt", "a_b_c_d_e_f_g_h.txt"},
	}
	for _, tc := range cases {
		got := SanitizeFileName(tc.in)
		if got != tc.want {
			t.Fatalf("SanitizeFileName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFileUploadAuthAndCollision(t *testing.T) {
	dir := t.TempDir()
	recvDir := filepath.Join(dir, "Downloads")
	store, err := config.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	cfg.ReceiveDir = recvDir
	// Persist custom receive dir via AddPairedDevice + config update
	if err := store.AddPairedDevice(config.PairedDevice{
		DeviceID:  "redmi-1",
		Name:      "Redmi K90",
		SharedKey: "supersecretkey1234567890",
		PairedAt:  time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	// Rewrite config.json with recvDir so store loads it cleanly.
	rawCfg, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	var m map[string]any
	_ = json.Unmarshal(rawCfg, &m)
	m["receive_dir"] = recvDir
	patched, _ := json.MarshalIndent(m, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "config.json"), patched, 0o600)
	store, err = config.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	cert, fp, err := auth.EnsureTLSCert(filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem"))
	if err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(fp)
	hist, err := history.NewPersistentStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(store, authMgr, hist, &history.EchoGuard{}, cert, fp)
	h := srv.Handler()

	// 1. Unauthenticated must fail closed with 401
	req := httptest.NewRequest(http.MethodPost, "/api/file/upload", bytes.NewReader([]byte("nope")))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauth upload, got %d", rec.Code)
	}

	// 2. Traversal filename + valid auth must land safely inside recvDir
	req2 := httptest.NewRequest(http.MethodPost, "/api/file/upload", bytes.NewReader([]byte("hello world")))
	signHeaders(req2, "redmi-1", "supersecretkey1234567890", "nonce-upload-1")
	req2.Header.Set("X-File-Name", url.PathEscape("../../测试文档.txt"))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(recvDir, "测试文档.txt"))
	if err != nil || string(data) != "hello world" {
		t.Fatalf("saved file mismatch: err=%v data=%q", err, string(data))
	}

	// 3. Duplicate upload must NOT overwrite, should become "测试文档 (1).txt"
	req3 := httptest.NewRequest(http.MethodPost, "/api/file/upload", bytes.NewReader([]byte("second copy")))
	signHeaders(req3, "redmi-1", "supersecretkey1234567890", "nonce-upload-2")
	req3.Header.Set("X-File-Name", url.PathEscape("测试文档.txt"))
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 for duplicate, got %d", rec3.Code)
	}
	data2, err := os.ReadFile(filepath.Join(recvDir, "测试文档 (1).txt"))
	if err != nil || string(data2) != "second copy" {
		t.Fatalf("collision file mismatch: err=%v data=%q", err, string(data2))
	}
	// Original file untouched
	orig, _ := os.ReadFile(filepath.Join(recvDir, "测试文档.txt"))
	if string(orig) != "hello world" {
		t.Fatalf("original file was overwritten: %q", string(orig))
	}
}

func TestPersistentUnlimitedHistoryAndSearch(t *testing.T) {
	dir := t.TempDir()
	h1, err := history.NewPersistentStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 65; i++ {
		txt := fmt.Sprintf("clipboard record #%d keyword_%02d", i, i)
		h1.Add(history.Item{
			ID:        fmt.Sprintf("id-%d", i),
			Type:      "text",
			Hash:      history.ComputeHash("text", []byte(txt)),
			Origin:    "Redmi",
			Text:      txt,
			Timestamp: time.Now().Unix(),
		})
	}
	if h1.Count() != 65 {
		t.Fatalf("expected 65 items (unlimited), got %d", h1.Count())
	}

	// Reload from disk to verify persistence
	h2, err := history.NewPersistentStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if h2.Count() != 65 {
		t.Fatalf("after reload expected 65 items, got %d", h2.Count())
	}
	res, total := h2.Search("keyword_42", "text", 0, 20)
	if total != 1 || len(res) != 1 || res[0].ID != "id-42" {
		t.Fatalf("search failed: total=%d len=%d res=%+v", total, len(res), res)
	}
}
