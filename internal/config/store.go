package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"ceraa/harness/flock"
	"ceraa/harness/redact"
	"ceraa/internal/paths"
)

// Store is the single writer of config.json.
//
// It exists because the Telegram menus and the CLI both edited the same file
// with a load, modify, save sequence and no lock, so a write from one could
// silently discard the other's change. Update makes that sequence atomic: the
// read, the edit and the write happen under one lock, against one path, so there
// is no window in which a second writer can be overwritten.
type Store struct {
	mu   sync.Mutex
	path string
}

// NewStore returns a Store for the canonical config path.
func NewStore() *Store { return &Store{path: paths.ConfigFile()} }

// NewStoreAt returns a Store for an explicit path. Tests use it so a run cannot
// reach the live install's config through a package-level default.
func NewStoreAt(path string) *Store { return &Store{path: path} }

// Path is the file this Store owns.
func (s *Store) Path() string { return s.path }

// Load reads the config from this Store's path, applying environment overrides.
func (s *Store) Load() (*Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *Store) loadLocked() (*Config, error) {
	cfg := DefaultConfig()
	if err := loadFileAt(cfg, s.path); err != nil {
		return nil, err
	}
	applyEnv(cfg)
	return cfg, nil
}

// loadPersistedLocked is the editing base for Update. Environment overrides are
// runtime-only: loading them here and writing the whole document back would
// silently turn CERAA_* values (including an env-configured provider)
// into permanent config.
func (s *Store) loadPersistedLocked() (*Config, error) {
	cfg := DefaultConfig()
	if err := loadFileAt(cfg, s.path); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Update applies fn to the stored config and writes the result back.
//
// The whole cycle is one critical section, so a caller changing the active
// provider cannot interleave with a caller changing a model and lose either
// write. fn receives the config as loaded, so it must not assume a cached copy.
func (s *Store) Update(fn func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	// The in-memory mutex covers goroutines, not a second address space. The CLI
	// edits this file while the daemon runs, and a second daemon started by hand
	// holds the same token and the same file, so two read-modify-write cycles
	// interleaved across processes silently discard one side's change. That is
	// how a provider switch confirmed on screen never took effect for the next
	// run. The lock file serialises every holder of this path, whatever process
	// it lives in; a dead holder releases on process exit, so there is nothing
	// stale to clean up.
	lock, err := flock.Acquire(s.path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Release()
	cfg, err := s.loadPersistedLocked()
	if err != nil {
		return err
	}
	if err := fn(cfg); err != nil {
		return err
	}
	return writeConfigAt(cfg, s.path)
}

// Replace writes a whole config document under the same lock Update
// holds. It exists for the few callers that legitimately hold a complete
// document (tests seeding an install); production edits go through
// Update so they re-read under the lock instead of overwriting a
// concurrent writer with a stale copy.
func (s *Store) Replace(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	lock, err := flock.Acquire(s.path + ".lock")
	if err != nil {
		return err
	}
	defer lock.Release()
	return writeConfigAt(cfg, s.path)
}

// loadFileAt reads one specific path, leaving loadedFrom alone: a Store reports
// its own path, and the global is only meaningful for the process-wide Load.
func loadFileAt(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			migrateContextLimits(cfg)
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.ProviderProfiles == nil {
		cfg.ProviderProfiles = map[string]ProviderProfile{}
	}
	migrateContextLimits(cfg)
	return nil
}

// writeConfigAt is the one config write path, shared by Store.Update,
// Store.Replace and Save: atomic temp-plus-rename, 0600, fsynced, with
// the redactor armed and the change audited by key name. Store.Update
// used to write through a plainer copy that skipped all three, so a
// menu edit landed with weaker guarantees than a CLI save.
func writeConfigAt(cfg *Config, path string) error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}
	// A config change can introduce a new credential; arm the redactor
	// with the new values before anything can log them.
	for _, value := range cfg.CredentialValues() {
		redact.RegisterLiteral(value)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create config temp file: %w", err)
	}
	tmpPath := tmp.Name()
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set config permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close config: %w", err)
	}
	previous, _ := os.ReadFile(path)
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	remove = false
	auditConfigChange(previous, data, cfg)
	return nil
}
