package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"clipbridge/internal/config"
	"clipbridge/internal/history"
)

const (
	maxFileUploadBytes int64  = 4 * 1024 * 1024 * 1024 // 4 GiB
	minFreeDiskBytes   uint64 = 512 * 1024 * 1024      // 512 MiB reserve
	copyBufSize               = 32 * 1024
)

func hasEnoughDiskSpace(dir string) bool {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return false
	}
	var freeAvail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeAvail, &totalBytes, &totalFree); err != nil {
		return true // Fail open only if OS volume query unsupported on virtual FS
	}
	return freeAvail >= minFreeDiskBytes
}

var windowsReservedNames = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {},
	"COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {},
	"LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
}

// SanitizeFileName cleans an untrusted upload filename against path traversal,
// control characters, illegal Windows characters, and reserved device names.
func SanitizeFileName(raw string) string {
	s := strings.TrimSpace(raw)
	if unescaped, err := url.PathUnescape(s); err == nil {
		s = unescaped
	}
	// Strip both POSIX and Windows path components.
	s = strings.ReplaceAll(s, "\\", "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}

	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		switch r {
		case '<', '>', ':', '"', '/', '\\', '|', '?', '*', ',':
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	clean := strings.Trim(b.String(), " .")
	if clean == "" || clean == "." || clean == ".." {
		return fmt.Sprintf("received_%d.bin", time.Now().Unix())
	}

	// Clamp filename length to 160 runes while preserving extension, then re-trim.
	ext := filepath.Ext(clean)
	runes := []rune(clean)
	if len(runes) > 160 {
		extRunes := []rune(ext)
		if len(extRunes) > 20 {
			extRunes = nil
		}
		keep := 160 - len(extRunes)
		if keep < 1 {
			keep = 1
		}
		clean = strings.Trim(string(runes[:keep])+string(extRunes), " .")
	}
	if clean == "" || clean == "." || clean == ".." {
		return fmt.Sprintf("received_%d.bin", time.Now().Unix())
	}

	// Guard against Windows reserved device names (including multi-extension forms like CON.tar.gz).
	firstSeg := strings.SplitN(clean, ".", 2)[0]
	if _, reserved := windowsReservedNames[strings.ToUpper(strings.TrimRight(firstSeg, " "))]; reserved {
		clean = "file_" + clean
	}
	return clean
}

func (s *Server) authenticateRequest(r *http.Request) (config.PairedDevice, bool) {
	devID := strings.TrimSpace(r.Header.Get("X-Device-Id"))
	ts := strings.TrimSpace(r.Header.Get("X-Timestamp"))
	nonce := strings.TrimSpace(r.Header.Get("X-Nonce"))
	sig := strings.TrimSpace(r.Header.Get("X-Signature"))
	if devID == "" || ts == "" || nonce == "" || sig == "" {
		return config.PairedDevice{}, false
	}
	dev, ok := s.cfg.GetPairedDevice(devID)
	if !ok {
		return config.PairedDevice{}, false
	}
	if err := s.authMgr.VerifyWSAuth(dev.SharedKey, devID, ts, nonce, sig); err != nil {
		return config.PairedDevice{}, false
	}
	return dev, true
}

func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dev, ok := s.authenticateRequest(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	if s.uploadSem != nil {
		select {
		case s.uploadSem <- struct{}{}:
			defer func() { <-s.uploadSem }()
		default:
			http.Error(w, "too many concurrent uploads", http.StatusTooManyRequests)
			return
		}
	}

	cfg := s.cfg.Get()
	recvDir := strings.TrimSpace(cfg.ReceiveDir)
	if recvDir == "" {
		recvDir = config.DefaultDownloadsDir()
	}
	if err := os.MkdirAll(recvDir, 0o755); err != nil {
		http.Error(w, "receive directory unavailable", http.StatusInternalServerError)
		return
	}
	realDir, err := filepath.EvalSymlinks(recvDir)
	if err != nil {
		http.Error(w, "receive directory invalid", http.StatusInternalServerError)
		return
	}
	if !hasEnoughDiskSpace(realDir) {
		http.Error(w, "insufficient disk space", http.StatusInsufficientStorage)
		return
	}

	safeName := SanitizeFileName(r.Header.Get("X-File-Name"))

	tmpFile, err := os.CreateTemp(realDir, ".clipbridge-upload-*.tmp")
	if err != nil {
		http.Error(w, "cannot create temp file", http.StatusInternalServerError)
		return
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	limitedBody := http.MaxBytesReader(w, r.Body, maxFileUploadBytes)
	buf := make([]byte, copyBufSize)
	written, copyErr := io.CopyBuffer(tmpFile, limitedBody, buf)
	closeErr := tmpFile.Close()
	if copyErr != nil || closeErr != nil {
		http.Error(w, "upload stream failed", http.StatusBadRequest)
		return
	}

	finalName, finalPath, err := s.commitUniqueFile(realDir, safeName, tmpPath)
	if err != nil {
		http.Error(w, "failed to save file", http.StatusInternalServerError)
		return
	}
	committed = true

	fromName := dev.Name
	if fromName == "" {
		fromName = dev.DeviceID
	}
	rec := history.FileRecord{
		ID:         newUploadID(),
		Name:       finalName,
		Path:       finalPath,
		Size:       written,
		FromDevice: fromName,
		Timestamp:  time.Now().Unix(),
	}
	if s.hist != nil {
		s.hist.AddFileRecord(rec)
	}
	if s.OnFileReceived != nil {
		go s.OnFileReceived(rec)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":        true,
		"id":        rec.ID,
		"file_name": finalName,
		"size":      written,
	})
}

func (s *Server) commitUniqueFile(realDir, safeName, tmpPath string) (string, string, error) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	ext := filepath.Ext(safeName)
	base := strings.TrimSuffix(safeName, ext)

	for i := 0; i < 1000; i++ {
		candidate := safeName
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		dst := filepath.Join(realDir, candidate)
		rel, err := filepath.Rel(realDir, dst)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", "", fmt.Errorf("invalid target path")
		}
		_, statErr := os.Lstat(dst)
		if statErr == nil {
			continue
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return "", "", statErr
		}
		srcPtr, err1 := windows.UTF16PtrFromString(tmpPath)
		dstPtr, err2 := windows.UTF16PtrFromString(dst)
		if err1 != nil || err2 != nil {
			return "", "", fmt.Errorf("invalid path encoding")
		}
		// MoveFileEx without MOVEFILE_REPLACE_EXISTING atomically prevents overwriting existing files.
		if err := windows.MoveFileEx(srcPtr, dstPtr, 0); err == nil {
			return candidate, dst, nil
		} else if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			continue
		} else {
			return "", "", err
		}
	}
	return "", "", fmt.Errorf("too many filename collisions")
}

func newUploadID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
