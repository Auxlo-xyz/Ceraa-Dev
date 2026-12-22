package config

import (
	"os"
	"path/filepath"
	"testing"
)

// A config saved under the old defaults carries stored limits below the
// new 350k default (a Codex profile at 200k is the live case). The
// one-time upgrade migration raises every stored nonzero limit below
// 350k, leaves an unset limit unset and a larger deliberate window
// alone, and records itself so a limit set below 350k afterwards is a
// decision, not another migration candidate.
func TestContextLimitMigrationTo350kOnUpgrade(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	seed := `{
  "llm": {"url": "https://example.invalid", "model": "base-model", "context_limit": 236000},
  "provider_profiles": {
    "codex": {"url": "https://example.invalid", "model": "gpt-x", "context_limit": 200000, "subscription": "codex"},
    "small": {"url": "https://example.invalid", "model": "tiny", "context_limit": 128000},
    "unset": {"url": "https://example.invalid", "model": "plain"},
    "wide": {"url": "https://example.invalid", "model": "huge", "context_limit": 500000}
  },
  "active_provider": "codex"
}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStoreAt(path)

	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.ContextLimit != 350000 {
		t.Errorf("base context limit = %d, want migrated 350000", cfg.LLM.ContextLimit)
	}
	for id, want := range map[string]int{
		"codex": 350000,
		"small": 350000,
		"unset": 0,
		"wide":  500000,
	} {
		if got := cfg.ProviderProfiles[id].ContextLimit; got != want {
			t.Errorf("profile %s context limit = %d, want %d", id, got, want)
		}
	}
	if !cfg.Context350kMigrated {
		t.Error("migration marker not set after load")
	}

	// Idempotent: loading again, still unsaved, changes nothing.
	again, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if again.ProviderProfiles["codex"].ContextLimit != 350000 || !again.Context350kMigrated {
		t.Errorf("second load = %+v, want migrated state held", again.ProviderProfiles["codex"])
	}

	// The marker and migrated values persist on the next save, and a
	// limit deliberately set below 350k after the migration stays set
	// across loads instead of being raised again.
	if err := store.Update(func(cfg *Config) error {
		profile := cfg.ProviderProfiles["codex"]
		profile.ContextLimit = 200000
		cfg.ProviderProfiles["codex"] = profile
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.ProviderProfiles["codex"].ContextLimit; got != 200000 {
		t.Errorf("deliberate post-migration limit = %d, want 200000 kept", got)
	}
	if got := reloaded.ProviderProfiles["small"].ContextLimit; got != 350000 {
		t.Errorf("migrated limit after save = %d, want 350000 persisted", got)
	}
	if !reloaded.Context350kMigrated {
		t.Error("migration marker not persisted")
	}
}

// A fresh install has nothing to migrate, and the marker is still
// recorded so the first profile the user saves with a deliberate small
// limit is never raised by a later load.
func TestContextLimitMigrationFreshInstall(t *testing.T) {
	store := NewStoreAt(filepath.Join(t.TempDir(), "config.json"))
	cfg, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Context350kMigrated {
		t.Error("fresh install load did not record the migration marker")
	}
	if cfg.LLM.ContextLimit != 0 {
		t.Errorf("fresh base context limit = %d, want unset", cfg.LLM.ContextLimit)
	}
}
