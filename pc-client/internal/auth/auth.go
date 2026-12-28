package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// EnsureTLSCert loads an existing self-signed ECDSA P-256 certificate/key pair
// or generates a new one. It returns the TLS certificate and the lowercase
// hex SHA-256 fingerprint of the leaf DER certificate.
func EnsureTLSCert(certPath, keyPath string) (tls.Certificate, string, error) {
	if certPath == "" || keyPath == "" {
		return tls.Certificate{}, "", errors.New("auth: empty certificate or key path")
	}

	if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil && len(cert.Certificate) > 0 {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err == nil && time.Now().Before(leaf.NotAfter) {
			cert.Leaf = leaf
			return cert, fingerprintDER(leaf.Raw), nil
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: generate key: %w", err)
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: generate serial: %w", err)
	}
	if serial.Sign() == 0 {
		serial = big.NewInt(1)
	}

	now := time.Now()
	template := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: "ClipBridge",
		},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost", "*.local"},
		IPAddresses: []net.IP{
			net.ParseIP("127.0.0.1"),
			net.ParseIP("::1"),
			net.ParseIP("10.0.0.1"),
			net.ParseIP("192.168.1.1"),
		},
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: create certificate: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: marshal private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := writeFileAtomic(certPath, certPEM, 0644); err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: write certificate: %w", err)
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0600); err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: write private key: %w", err)
	}

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: build tls certificate: %w", err)
	}

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("auth: parse generated certificate: %w", err)
	}
	tlsCert.Leaf = leaf

	return tlsCert, fingerprintDER(der), nil
}

func fingerprintDER(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PairingInfo describes an active one-time pairing window.
type PairingInfo struct {
	Token     string
	Code      string
	ExpiresAt time.Time
	CertFP    string
}

// Manager handles pairing windows, WebSocket authentication and nonce replay
// protection.
type Manager struct {
	mu           sync.Mutex
	certFP       string
	pairing      *PairingInfo
	pairFailures int
	nonces       map[string]int64
}

// NewManager creates a Manager bound to the given certificate fingerprint.
func NewManager(certFP string) *Manager {
	return &Manager{
		certFP: certFP,
		nonces: make(map[string]int64),
	}
}

const pairingTTL = 120 * time.Second

// StartPairing begins a new 120-second, single-use pairing window.
func (m *Manager) StartPairing() PairingInfo {
	token, err := randomHex(16)
	if err != nil {
		token = ""
	}

	code := ""
	if n, err := rand.Int(rand.Reader, big.NewInt(1000000)); err == nil {
		code = fmt.Sprintf("%06d", n.Int64())
	}

	info := PairingInfo{
		Token:     token,
		Code:      code,
		ExpiresAt: time.Now().Add(pairingTTL),
		CertFP:    m.certFP,
	}

	m.mu.Lock()
	m.pairing = &info
	m.pairFailures = 0
	m.mu.Unlock()

	return info
}

// StopPairing immediately closes any active pairing window.
func (m *Manager) StopPairing() {
	m.mu.Lock()
	m.pairing = nil
	m.pairFailures = 0
	m.mu.Unlock()
}

// IsPairingActive reports whether a non-expired pairing window is active.
func (m *Manager) IsPairingActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pairing == nil {
		return false
	}
	if time.Now().After(m.pairing.ExpiresAt) {
		m.pairing = nil
		m.pairFailures = 0
		return false
	}
	return true
}

// CurrentPairing returns a copy of the active pairing info, if any.
func (m *Manager) CurrentPairing() (PairingInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pairing == nil {
		return PairingInfo{}, false
	}
	if time.Now().After(m.pairing.ExpiresAt) {
		m.pairing = nil
		m.pairFailures = 0
		return PairingInfo{}, false
	}
	return *m.pairing, true
}

// ConsumePairing validates a pairing token or code and, only on success,
// closes the window and returns a fresh 64-hex-character shared key.
func (m *Manager) ConsumePairing(token, code string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pairing == nil {
		return "", false
	}
	if time.Now().After(m.pairing.ExpiresAt) {
		m.pairing = nil
		return "", false
	}

	p := *m.pairing

	tokenOK := token != "" && p.Token != "" &&
		subtle.ConstantTimeCompare([]byte(token), []byte(p.Token)) == 1
	codeOK := code != "" && p.Code != "" &&
		subtle.ConstantTimeCompare([]byte(code), []byte(p.Code)) == 1

	if !tokenOK && !codeOK {
		m.pairFailures++
		if m.pairFailures >= 5 {
			m.pairing = nil
			m.pairFailures = 0
		}
		return "", false
	}

	m.pairing = nil
	m.pairFailures = 0

	key, err := randomHex(32)
	if err != nil {
		return "", false
	}
	return key, true
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// SignRequest computes the lowercase hex HMAC-SHA256 signature over
// deviceID + ":" + ts + ":" + nonce.
func SignRequest(sharedKey, deviceID string, ts int64, nonce string) string {
	mac := hmac.New(sha256.New, []byte(sharedKey))
	mac.Write([]byte(deviceID))
	mac.Write([]byte(":"))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte(":"))
	mac.Write([]byte(nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

const (
	wsTimestampWindow = 120 * time.Second
	nonceTTLSeconds   = int64(180)
)

// VerifyWSAuth verifies a WebSocket handshake signature, timestamp window and
// nonce replay protection. It fails closed on any invalid or empty input.
func (m *Manager) VerifyWSAuth(sharedKey, deviceID, tsStr, nonce, sig string) error {
	if sharedKey == "" || deviceID == "" || tsStr == "" || nonce == "" || sig == "" {
		return errors.New("auth: missing credential")
	}
	if len(nonce) < 8 {
		return errors.New("auth: nonce too short")
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return errors.New("auth: invalid timestamp")
	}

	now := time.Now().Unix()
	diff := now - ts
	if diff < 0 {
		diff = -diff
	}
	if time.Duration(diff)*time.Second > wsTimestampWindow {
		return errors.New("auth: timestamp outside allowed window")
	}

	expected := SignRequest(sharedKey, deviceID, ts, nonce)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(sig)) != 1 {
		return errors.New("auth: invalid signature")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.nonces == nil {
		m.nonces = make(map[string]int64)
	}

	current := time.Now().Unix()
	for k, seen := range m.nonces {
		if current-seen > nonceTTLSeconds {
			delete(m.nonces, k)
		}
	}

	if seen, ok := m.nonces[nonce]; ok && current-seen <= nonceTTLSeconds {
		return errors.New("auth: nonce replay detected")
	}
	if len(m.nonces) >= 4096 {
		return errors.New("auth: nonce cache full")
	}

	m.nonces[nonce] = current
	return nil
}

// DeviceIDHash16 returns the lowercase hex of the first 8 bytes of
// sha256(deviceID), i.e. 16 hex characters.
func DeviceIDHash16(deviceID string) string {
	sum := sha256.Sum256([]byte(deviceID))
	return hex.EncodeToString(sum[:8])
}
