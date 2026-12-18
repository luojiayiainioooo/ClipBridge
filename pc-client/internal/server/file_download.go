package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	outboundOfferTTL   = 10 * time.Minute
	maxOutboundOffers  = 8
)

type outboundOffer struct {
	ID             string
	Name           string
	TempPath       string
	Size           int64
	SHA256         string
	TargetDeviceID string
	ExpiresAt      time.Time
}

func newOfferID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) pruneOutboundLocked(now time.Time) {
	if s.outboundOffers == nil {
		return
	}
	for id, of := range s.outboundOffers {
		if now.After(of.ExpiresAt) {
			_ = os.Remove(of.TempPath)
			delete(s.outboundOffers, id)
		}
	}
	for len(s.outboundOffers) >= maxOutboundOffers {
		var oldestID string
		var oldestExp time.Time
		for id, of := range s.outboundOffers {
			if oldestID == "" || of.ExpiresAt.Before(oldestExp) {
				oldestID = id
				oldestExp = of.ExpiresAt
			}
		}
		if oldestID == "" {
			break
		}
		_ = os.Remove(s.outboundOffers[oldestID].TempPath)
		delete(s.outboundOffers, oldestID)
	}
}

func (s *Server) cleanupOutboundOffers() {
	s.outboundMu.Lock()
	defer s.outboundMu.Unlock()
	for id, of := range s.outboundOffers {
		_ = os.Remove(of.TempPath)
		delete(s.outboundOffers, id)
	}
}

// OfferFileToDevices 将电脑端选择的文件流式缓存为受控临时文件，并通过已认证 WSS 推送给在线安卓设备下载。
func (s *Server) OfferFileToDevices(rawName string, body io.Reader, targetDeviceID string) (string, int, error) {
	if body == nil {
		return "", 0, fmt.Errorf("empty body")
	}
	safeName := SanitizeFileName(rawName)
	tmp, err := os.CreateTemp("", "clipbridge-out-*")
	if err != nil {
		return "", 0, err
	}
	tmpPath := tmp.Name()

	h := sha256.New()
	limited := io.LimitReader(body, maxFileUploadBytes+1)
	buf := make([]byte, copyBufSize)
	written, copyErr := io.CopyBuffer(io.MultiWriter(tmp, h), limited, buf)
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if copyErr != nil {
			return "", 0, copyErr
		}
		return "", 0, closeErr
	}
	if written > maxFileUploadBytes {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("file too large")
	}

	id := newOfferID()
	shaHex := hex.EncodeToString(h.Sum(nil))
	now := time.Now()

	s.outboundMu.Lock()
	if s.outboundOffers == nil {
		s.outboundOffers = make(map[string]*outboundOffer)
	}
	s.pruneOutboundLocked(now)
	s.outboundOffers[id] = &outboundOffer{
		ID:             id,
		Name:           safeName,
		TempPath:       tmpPath,
		Size:           written,
		SHA256:         shaHex,
		TargetDeviceID: strings.TrimSpace(targetDeviceID),
		ExpiresAt:      now.Add(outboundOfferTTL),
	}
	s.outboundMu.Unlock()

	msg := WSMessage{
		Type:   "file_offer",
		ID:     id,
		Text:   safeName,
		Hash:   shaHex,
		Size:   written,
		Origin: s.cfg.Get().PCName,
		TS:     now.Unix(),
	}

	s.mu.Lock()
	targets := make([]*wsClient, 0, len(s.clients))
	for c := range s.clients {
		if targetDeviceID == "" || c.deviceID == targetDeviceID {
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()

	sent := 0
	for _, c := range targets {
		if err := c.writeJSON(msg); err == nil {
			sent++
		}
	}
	if sent == 0 {
		s.outboundMu.Lock()
		if of, ok := s.outboundOffers[id]; ok {
			_ = os.Remove(of.TempPath)
			delete(s.outboundOffers, id)
		}
		s.outboundMu.Unlock()
		return "", 0, fmt.Errorf("当前没有在线的安卓设备")
	}
	return id, sent, nil
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dev, ok := s.authenticateRequest(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	now := time.Now()
	s.outboundMu.Lock()
	var of *outboundOffer
	if s.outboundOffers != nil {
		cand := s.outboundOffers[id]
		if cand != nil {
			if now.After(cand.ExpiresAt) {
				_ = os.Remove(cand.TempPath)
				delete(s.outboundOffers, id)
			} else if cand.TargetDeviceID == "" || cand.TargetDeviceID == dev.DeviceID {
				of = cand
			}
		}
	}
	s.outboundMu.Unlock()

	if of == nil {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(of.TempPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(of.Size, 10))
	w.Header().Set("X-File-Name", url.PathEscape(of.Name))
	w.Header().Set("X-File-Sha256", of.SHA256)
	buf := make([]byte, copyBufSize)
	_, _ = io.CopyBuffer(w, f, buf)
}
