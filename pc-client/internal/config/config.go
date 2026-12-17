package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows/registry"
)

const (
	defaultWSPort          = 28474
	defaultUDPDiscoverPort = 28473
	configFileName         = "config.json"
	autostartRegPath       = `Software\Microsoft\Windows\CurrentVersion\Run`
	autostartValueName     = "ClipBridge"
)

// PairedDevice describes a paired device entry.
type PairedDevice struct {
	DeviceID  string `json:"device_id"`
	Name      string `json:"name"`
	SharedKey string `json:"shared_key"`
	PairedAt  int64  `json:"paired_at"`
}

// Config is the persisted client configuration.
type Config struct {
	PCName          string                  `json:"pc_name"`
	WSPort          int                     `json:"ws_port"`
	UDPDiscoverPort int                     `json:"udp_discover_port"`
	ReceiveDir      string                  `json:"receive_dir"`
	PairedDevices   map[string]PairedDevice `json:"paired_devices"`
	Paused          bool                    `json:"paused"`
}

// DefaultDownloadsDir resolves the user's real Windows Downloads folder.
func DefaultDownloadsDir() string {
	if k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Explorer\User Shell Folders`, registry.QUERY_VALUE); err == nil {
		defer k.Close()
		if val, _, err := k.GetStringValue("{374DE290-123F-4565-9164-39C4925E467B}"); err == nil && strings.TrimSpace(val) != "" {
			expanded := os.ExpandEnv(strings.ReplaceAll(val, "%USERPROFILE%", "$USERPROFILE"))
			if strings.Contains(expanded, "%") {
				expanded = expandWindowsEnv(val)
			}
			if expanded != "" {
				return filepath.Clean(expanded)
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "Downloads")
	}
	return filepath.Join(DefaultDir(), "Downloads")
}

func expandWindowsEnv(s string) string {
	out := s
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		out = strings.ReplaceAll(out, "%"+k+"%", v)
		out = strings.ReplaceAll(out, "%"+strings.ToUpper(k)+"%", v)
	}
	return out
}

func (c *Config) applyDefaults() {
	if c.WSPort == 0 {
		c.WSPort = defaultWSPort
	}
	if c.UDPDiscoverPort == 0 {
		c.UDPDiscoverPort = defaultUDPDiscoverPort
	}
	if strings.TrimSpace(c.ReceiveDir) == "" {
		c.ReceiveDir = DefaultDownloadsDir()
	}
	if c.PairedDevices == nil {
		c.PairedDevices = map[string]PairedDevice{}
	}
}

func (c Config) clone() Config {
	out := c
	out.PairedDevices = make(map[string]PairedDevice, len(c.PairedDevices))
	for k, v := range c.PairedDevices {
		out.PairedDevices[k] = v
	}
	return out
}

// Store atomically persists Config to disk.
type Store struct {
	mu  sync.RWMutex
	dir string
	cfg Config
}

// DefaultDir returns %APPDATA%\ClipBridge or a sensible fallback.
func DefaultDir() string {
	if dir := os.Getenv("APPDATA"); dir != "" {
		return filepath.Join(dir, "ClipBridge")
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "ClipBridge")
	}
	return filepath.Join(".", "ClipBridge")
}

// NewStore loads (or creates) the config in dir.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		dir = DefaultDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("config: mkdir %q: %w", dir, err)
	}
	s := &Store{dir: dir}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) path() string {
	return filepath.Join(s.dir, configFileName)
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.cfg = Config{}
			s.cfg.applyDefaults()
			return s.saveLocked()
		}
		return fmt.Errorf("config: read: %w", err)
	}
	var cfg Config
	if len(data) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("config: unmarshal: %w", err)
		}
	}
	cfg.applyDefaults()
	for id, d := range cfg.PairedDevices {
		d.SharedKey = unprotectSecret(d.SharedKey)
		cfg.PairedDevices[id] = d
	}
	s.cfg = cfg
	return nil
}

func (s *Store) saveLocked() error {
	toDisk := s.cfg.clone()
	for id, d := range toDisk.PairedDevices {
		d.SharedKey = protectSecret(d.SharedKey)
		toDisk.PairedDevices[id] = d
	}
	data, err := json.MarshalIndent(toDisk, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("config: write tmp: %w", err)
	}
	if err := os.Rename(tmp, s.path()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("config: rename: %w", err)
	}
	return nil
}

// Get returns a deep copy of the current configuration.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.clone()
}

// Save persists the current configuration atomically.
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// AddPairedDevice inserts or replaces a paired device.
func (s *Store) AddPairedDevice(d PairedDevice) error {
	if d.DeviceID == "" {
		return errors.New("config: device id required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.PairedDevices == nil {
		s.cfg.PairedDevices = map[string]PairedDevice{}
	}
	prev, existed := s.cfg.PairedDevices[d.DeviceID]
	s.cfg.PairedDevices[d.DeviceID] = d
	if err := s.saveLocked(); err != nil {
		if existed {
			s.cfg.PairedDevices[d.DeviceID] = prev
		} else {
			delete(s.cfg.PairedDevices, d.DeviceID)
		}
		return err
	}
	return nil
}

// RemovePairedDevice deletes a paired device by DeviceID.
func (s *Store) RemovePairedDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, existed := s.cfg.PairedDevices[id]
	if !existed {
		return nil
	}
	delete(s.cfg.PairedDevices, id)
	if err := s.saveLocked(); err != nil {
		s.cfg.PairedDevices[id] = prev
		return err
	}
	return nil
}

// GetPairedDevice fetches a paired device by DeviceID.
func (s *Store) GetPairedDevice(id string) (PairedDevice, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.cfg.PairedDevices[id]
	return d, ok
}

// FindDeviceByIDHash finds a paired device by its 16-hex ID hash.
func (s *Store) FindDeviceByIDHash(hash16 string) (PairedDevice, bool) {
	if hash16 == "" {
		return PairedDevice{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id, d := range s.cfg.PairedDevices {
		if deviceIDHash16(id) == hash16 {
			return d, true
		}
	}
	return PairedDevice{}, false
}

// SetPaused updates and persists the paused flag.
func (s *Store) SetPaused(paused bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.cfg.Paused
	s.cfg.Paused = paused
	if err := s.saveLocked(); err != nil {
		s.cfg.Paused = prev
		return err
	}
	return nil
}

// IsPaused reports whether syncing is paused.
func (s *Store) IsPaused() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Paused
}

func deviceIDHash16(deviceID string) string {
	sum := sha256.Sum256([]byte(deviceID))
	return hex.EncodeToString(sum[:8])
}

// IsAutostartEnabled reports whether the ClipBridge Run registry value exists.
func IsAutostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartRegPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	if _, _, err := k.GetStringValue(autostartValueName); err != nil {
		return false
	}
	return true
}

// SetAutostart enables or disables autostart via HKCU Run.
func SetAutostart(enable bool, exePath string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartRegPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return fmt.Errorf("config: open autostart key: %w", err)
	}
	defer k.Close()
	if enable {
		if exePath == "" {
			return errors.New("config: exePath required")
		}
		val := fmt.Sprintf("\"%s\"", exePath)
		if err := k.SetStringValue(autostartValueName, val); err != nil {
			return fmt.Errorf("config: set autostart: %w", err)
		}
		return nil
	}
	if err := k.DeleteValue(autostartValueName); err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("config: delete autostart: %w", err)
	}
	return nil
}