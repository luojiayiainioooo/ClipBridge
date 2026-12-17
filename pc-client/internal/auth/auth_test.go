package auth

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestTLSCertAndPairingFailClosed(t *testing.T) {
	dir := t.TempDir()
	cert, fp, err := EnsureTLSCert(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatalf("EnsureTLSCert failed: %v", err)
	}
	if len(cert.Certificate) == 0 || len(fp) != 64 {
		t.Fatalf("unexpected cert/fp: len(cert)=%d fp=%q", len(cert.Certificate), fp)
	}

	mgr := NewManager(fp)
	// Fail-closed when pairing not active
	if _, ok := mgr.ConsumePairing("anything", "123456"); ok {
		t.Fatal("expected ConsumePairing to fail when pairing is inactive")
	}

	info := mgr.StartPairing()
	if len(info.Token) < 16 || len(info.Code) != 6 {
		t.Fatalf("invalid pairing info: %+v", info)
	}
	// Wrong token & code must fail and keep window open or reject
	if _, ok := mgr.ConsumePairing("wrong", "000000"); ok {
		t.Fatal("expected wrong credentials to be rejected")
	}
	// Valid code succeeds once and immediately closes window
	key, ok := mgr.ConsumePairing("", info.Code)
	if !ok || len(key) != 64 {
		t.Fatalf("expected valid code to succeed, ok=%v keylen=%d", ok, len(key))
	}
	if mgr.IsPairingActive() {
		t.Fatal("pairing window must close immediately after consumption")
	}
	// Replay same code must fail
	if _, ok := mgr.ConsumePairing("", info.Code); ok {
		t.Fatal("expected replay pairing to fail")
	}
}

func TestWSAuthHMACAndReplay(t *testing.T) {
	mgr := NewManager("deadbeef")
	sharedKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	devID := "redmi-device-1"
	now := time.Now().Unix()
	nonce := "aabbccdd11223344"

	sig := SignRequest(sharedKey, devID, now, nonce)
	if err := mgr.VerifyWSAuth(sharedKey, devID, strconv.FormatInt(now, 10), nonce, sig); err != nil {
		t.Fatalf("valid auth failed: %v", err)
	}
	// Replay same nonce must fail
	if err := mgr.VerifyWSAuth(sharedKey, devID, strconv.FormatInt(now, 10), nonce, sig); err == nil {
		t.Fatal("expected replay nonce to be rejected")
	}
	// Expired timestamp must fail
	oldTS := now - 120
	oldSig := SignRequest(sharedKey, devID, oldTS, "1122334455667788")
	if err := mgr.VerifyWSAuth(sharedKey, devID, strconv.FormatInt(oldTS, 10), "1122334455667788", oldSig); err == nil {
		t.Fatal("expected expired timestamp to be rejected")
	}
	// Wrong key must fail
	if err := mgr.VerifyWSAuth("ffffffff", devID, strconv.FormatInt(now, 10), "9988776655443322", sig); err == nil {
		t.Fatal("expected wrong key to be rejected")
	}
}
