package history

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	MaxItems      = 30
	HotCacheItems = 200
	MaxTextBytes  = 2 * 1024 * 1024
	MaxImageBytes = 15 * 1024 * 1024
	MaxImageDim   = 8192
	EchoWindow    = 2500 * time.Millisecond
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// Item represents a single clipboard history entry.
type Item struct {
	ID        string `json:"id"`
	Type      string `json:"type"` // "text" or "image"
	Hash      string `json:"hash"`
	Origin    string `json:"origin"`
	Text      string `json:"text,omitempty"`
	ImagePNG  []byte `json:"-"`
	ImagePath string `json:"image_path,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Timestamp int64  `json:"timestamp"`
}

// FileRecord represents a file received from a paired mobile device.
type FileRecord struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	FromDevice string `json:"from_device"`
	Timestamp  int64  `json:"timestamp"`
}

// ComputeHash returns lowercase hex sha256 of itemType + ":" + raw.
func ComputeHash(itemType string, raw []byte) string {
	h := sha256.New()
	h.Write([]byte(itemType))
	h.Write([]byte(":"))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// ValidatePNG verifies size, PNG magic header, and dimensions.
func ValidatePNG(data []byte) (width, height int, err error) {
	if len(data) == 0 {
		return 0, 0, errors.New("empty image data")
	}
	if len(data) > MaxImageBytes {
		return 0, 0, fmt.Errorf("image too large: %d bytes exceeds %d", len(data), MaxImageBytes)
	}
	if len(data) < len(pngMagic) || !bytes.Equal(data[:len(pngMagic)], pngMagic) {
		return 0, 0, errors.New("invalid PNG magic header")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, fmt.Errorf("decode PNG config: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, fmt.Errorf("invalid PNG dimensions: %dx%d", cfg.Width, cfg.Height)
	}
	if cfg.Width > MaxImageDim || cfg.Height > MaxImageDim {
		return 0, 0, fmt.Errorf("PNG dimensions %dx%d exceed max %d", cfg.Width, cfg.Height, MaxImageDim)
	}
	if int64(cfg.Width)*int64(cfg.Height) > 16*1024*1024 {
		return 0, 0, fmt.Errorf("PNG pixel count %dx%d exceeds 16M limit", cfg.Width, cfg.Height)
	}
	return cfg.Width, cfg.Height, nil
}

// EchoGuard suppresses echoes of recently applied hashes within EchoWindow.
type EchoGuard struct {
	mu    sync.Mutex
	seen  map[string]time.Time
}

// MarkApplied records that hash was applied at the current time.
func (g *EchoGuard) MarkApplied(hash string) {
	if hash == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen == nil {
		g.seen = make(map[string]time.Time)
	}
	now := time.Now()
	g.pruneLocked(now)
	g.seen[hash] = now
}

// ShouldSuppress reports whether hash was applied within EchoWindow.
func (g *EchoGuard) ShouldSuppress(hash string) bool {
	if hash == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen == nil {
		return false
	}
	now := time.Now()
	g.pruneLocked(now)
	t, ok := g.seen[hash]
	if !ok {
		return false
	}
	return now.Sub(t) <= EchoWindow
}

func (g *EchoGuard) pruneLocked(now time.Time) {
	for h, t := range g.seen {
		if now.Sub(t) > EchoWindow {
			delete(g.seen, h)
		}
	}
}

// Ring is a thread-safe, newest-first history store.
// When unlimited is true, all items are persisted to disk while RAM holds only
// the newest HotCacheItems entries so long-term memory stays bounded.
type Ring struct {
	mu         sync.RWMutex
	max        int
	unlimited  bool
	dir        string
	totalCount int
	items      []Item
	files      []FileRecord
}

// NewRing creates an in-memory Ring holding at most max items.
func NewRing(max int) *Ring {
	if max < 0 {
		max = 0
	}
	return &Ring{max: max}
}

// NewPersistentStore creates an unlimited history store persisted under dir.
func NewPersistentStore(dir string) (*Ring, error) {
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		return nil, fmt.Errorf("history: mkdir: %w", err)
	}
	r := &Ring{
		unlimited: true,
		dir:       dir,
	}
	r.loadFromDisk()
	r.loadFilesFromDisk()
	return r, nil
}

func (r *Ring) historyFilePath() string {
	return filepath.Join(r.dir, "history.jsonl")
}

func (r *Ring) filesLogPath() string {
	return filepath.Join(r.dir, "received_files.jsonl")
}

func (r *Ring) loadFromDisk() {
	f, err := os.Open(r.historyFilePath())
	if err != nil {
		return
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32*1024)
	// 流式读取全量条数，但内存仅保留最新 HotCacheItems 条热缓存，防止长年使用导致常驻内存膨胀。
	ringBuf := make([]Item, HotCacheItems)
	count := 0
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var it Item
				if jErr := json.Unmarshal(line, &it); jErr == nil && it.ID != "" {
					ringBuf[count%HotCacheItems] = it
					count++
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			break
		}
	}
	r.totalCount = count
	keep := minInt(count, HotCacheItems)
	loaded := make([]Item, keep)
	for i := 0; i < keep; i++ {
		idx := (count - 1 - i) % HotCacheItems
		loaded[i] = ringBuf[idx]
	}
	r.items = loaded
}

func (r *Ring) readAllDiskNewestFirst() []Item {
	f, err := os.Open(r.historyFilePath())
	if err != nil {
		return nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32*1024)
	var loaded []Item
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var it Item
				if jErr := json.Unmarshal(line, &it); jErr == nil && it.ID != "" {
					loaded = append(loaded, it)
				}
			}
		}
		if err != nil {
			break
		}
	}
	for i, j := 0, len(loaded)-1; i < j; i, j = i+1, j-1 {
		loaded[i], loaded[j] = loaded[j], loaded[i]
	}
	return loaded
}

func (r *Ring) loadFilesFromDisk() {
	f, err := os.Open(r.filesLogPath())
	if err != nil {
		return
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32*1024)
	var loaded []FileRecord
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSpace(line)
			if len(line) > 0 {
				var rec FileRecord
				if jErr := json.Unmarshal(line, &rec); jErr == nil && rec.ID != "" {
					loaded = append(loaded, rec)
				}
			}
		}
		if err != nil {
			break
		}
	}
	for i, j := 0, len(loaded)-1; i < j; i, j = i+1, j-1 {
		loaded[i], loaded[j] = loaded[j], loaded[i]
	}
	r.files = loaded
}

func (r *Ring) appendJSONL(path string, v any) {
	if r.dir == "" {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}

// Add inserts item newest-first, deduplicating against the top item when the
// hash matches. When bounded, caps the ring to max items; when persistent,
// saves text to history.jsonl and image bytes to images/<hash>.png.
func (r *Ring) Add(item Item) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.unlimited && r.max <= 0 {
		return
	}
	if len(r.items) > 0 && r.items[0].Hash == item.Hash {
		return
	}

	stored := item
	if r.unlimited && r.dir != "" {
		if stored.Type == "image" && len(stored.ImagePNG) > 0 {
			safeHash := stored.Hash
			if len(safeHash) > 32 {
				safeHash = safeHash[:32]
			}
			if safeHash == "" {
				safeHash = stored.ID
			}
			imgPath := filepath.Join(r.dir, "images", safeHash+".png")
			if err := os.WriteFile(imgPath, stored.ImagePNG, 0o600); err == nil {
				stored.ImagePath = imgPath
				// Keep RAM tiny: images are loaded on demand from disk.
				stored.ImagePNG = nil
			}
		}
		r.appendJSONL(r.historyFilePath(), stored)
	}

	limit := r.max
	if r.unlimited {
		r.totalCount++
		limit = HotCacheItems
	}
	if len(r.items) < limit {
		r.items = append(r.items, Item{})
	}
	copy(r.items[1:], r.items[:len(r.items)-1])
	r.items[0] = stored
}

// List returns a copy of items in newest-first order.
func (r *Ring) List() []Item {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.items) == 0 {
		return nil
	}
	out := make([]Item, len(r.items))
	copy(out, r.items)
	return out
}

// Count returns total stored clipboard history count.
func (r *Ring) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.unlimited {
		return r.totalCount
	}
	return len(r.items)
}

// Search filters items by case-insensitive substring (matching Text or Origin)
// and optional itemType ("text" or "image"), returning a page and total matches.
func (r *Ring) Search(query, itemType string, offset, limit int) ([]Item, int) {
	r.mu.RLock()
	q := strings.ToLower(strings.TrimSpace(query))
	t := strings.ToLower(strings.TrimSpace(itemType))
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	// 当持久化历史超过内存热缓存上限，且存在搜索词/类型过滤/翻页越界时，按需扫描磁盘全量历史。
	needDiskScan := r.unlimited && r.dir != "" && r.totalCount > len(r.items) && (q != "" || (t != "" && t != "all") || offset+limit > len(r.items))
	if !needDiskScan {
		matched := make([]Item, 0, minInt(limit, len(r.items)))
		total := 0
		for _, it := range r.items {
			if t != "" && t != "all" && it.Type != t {
				continue
			}
			if q != "" {
				if !strings.Contains(strings.ToLower(it.Text), q) &&
					!strings.Contains(strings.ToLower(it.Origin), q) {
					continue
				}
			}
			if total >= offset && len(matched) < limit {
				matched = append(matched, it)
			}
			total++
		}
		if r.unlimited && q == "" && (t == "" || t == "all") {
			total = r.totalCount
		}
		r.mu.RUnlock()
		return matched, total
	}
	r.mu.RUnlock()

	all := r.readAllDiskNewestFirst()
	matched := make([]Item, 0, minInt(limit, len(all)))
	total := 0
	for _, it := range all {
		if t != "" && t != "all" && it.Type != t {
			continue
		}
		if q != "" {
			if !strings.Contains(strings.ToLower(it.Text), q) &&
				!strings.Contains(strings.ToLower(it.Origin), q) {
				continue
			}
		}
		if total >= offset && len(matched) < limit {
			matched = append(matched, it)
		}
		total++
	}
	return matched, total
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Get returns the item with the given ID, hydrating ImagePNG from disk if needed.
func (r *Ring) Get(id string) (Item, bool) {
	r.mu.RLock()
	var found Item
	ok := false
	for _, it := range r.items {
		if it.ID == id {
			found = it
			ok = true
			break
		}
	}
	needDisk := !ok && r.unlimited && r.dir != "" && r.totalCount > len(r.items)
	r.mu.RUnlock()

	if needDisk {
		for _, it := range r.readAllDiskNewestFirst() {
			if it.ID == id {
				found = it
				ok = true
				break
			}
		}
	}
	if !ok {
		return Item{}, false
	}
	if found.Type == "image" && len(found.ImagePNG) == 0 && found.ImagePath != "" {
		if data, err := os.ReadFile(found.ImagePath); err == nil {
			found.ImagePNG = data
		}
	}
	return found, true
}

// Clear removes all clipboard history items (including persisted disk files).
func (r *Ring) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = nil
	r.totalCount = 0
	if r.unlimited && r.dir != "" {
		_ = os.Remove(r.historyFilePath())
		imgDir := filepath.Join(r.dir, "images")
		if entries, err := os.ReadDir(imgDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					_ = os.Remove(filepath.Join(imgDir, e.Name()))
				}
			}
		}
	}
}

// AddFileRecord appends a received file record newest-first and persists it.
func (r *Ring) AddFileRecord(rec FileRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unlimited && r.dir != "" {
		r.appendJSONL(r.filesLogPath(), rec)
	}
	next := make([]FileRecord, 0, len(r.files)+1)
	next = append(next, rec)
	next = append(next, r.files...)
	r.files = next
}

// ListFileRecords returns up to limit recent received file records.
func (r *Ring) ListFileRecords(limit int) []FileRecord {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.files) == 0 {
		return nil
	}
	n := len(r.files)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]FileRecord, n)
	copy(out, r.files[:n])
	return out
}

// GetFileRecord returns a received file record by ID.
func (r *Ring) GetFileRecord(id string) (FileRecord, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, f := range r.files {
		if f.ID == id {
			return f, true
		}
	}
	return FileRecord{}, false
}
