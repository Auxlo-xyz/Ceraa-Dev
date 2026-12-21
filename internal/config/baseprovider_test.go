package config

import "testing"

// The provider selection lives in config.json alone. A bridge-state.json
// provider selection is not consulted, and the base llm block serves
// under the "config" label when no named profile is selected.
func TestBaseBlockServesAsConfigProvider(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LLM.URL = "https://config.example"
	cfg.LLM.Model = "config/model"
	cfg.LLM.PromptCacheMode = "auto"

	got := cfg.ActiveLLM()
	if got.URL != "https://config.example" || got.Model != "config/model" || got.PromptCacheMode != "auto" {
		t.Errorf("ActiveLLM = %+v, want the base block", got)
	}
	if id := cfg.EffectiveProviderID(); id != "config" {
		t.Errorf("EffectiveProviderID = %q, want config", id)
	}
	profile, ok := cfg.ProviderProfile("config")
	if !ok || profile.Model != "config/model" {
		t.Errorf("ProviderProfile(config) = %+v, %v", profile, ok)
	}
	ids := cfg.ProviderIDs()
	if len(ids) != 1 || ids[0] != "config" {
		t.Errorf("ProviderIDs = %v, want [config]", ids)
	}
}

// A selected named profile wins over the base block, and a stored
// profile named "config" is an ordinary named profile.
func TestNamedProfileWinsOverBaseBlock(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LLM.URL = "https://base.example"
	cfg.LLM.Model = "base/model"
	cfg.ActiveProvider = "work"
	cfg.ProviderProfiles = map[string]ProviderProfile{
		"work":   {URL: "https://work.example", Model: "work/model"},
		"config": {URL: "https://stored.example", Model: "stored/model"},
	}
	if got := cfg.ActiveLLM(); got.URL != "https://work.example" {
		t.Errorf("ActiveLLM url = %q, want the named profile", got.URL)
	}
	if profile, _ := cfg.ProviderProfile("config"); profile.URL != "https://stored.example" {
		t.Errorf("stored config profile = %q, want it while a selection stands", profile.URL)
	}
}

// A fresh install has no provider at all: the compiled tuning defaults
// in the base block do not invent one.
func TestUnconfiguredBaseBlockServesNothing(t *testing.T) {
	cfg := DefaultConfig()
	if got := cfg.ActiveLLM(); got.URL != "" || got.Model != "" {
		t.Errorf("ActiveLLM = %+v, want unconfigured", got)
	}
	if id := cfg.EffectiveProviderID(); id != "" {
		t.Errorf("EffectiveProviderID = %q, want empty", id)
	}
	if ids := cfg.ProviderIDs(); len(ids) != 0 {
		t.Errorf("ProviderIDs = %v, want none", ids)
	}
}

// The retired synthetic "default" selection selects nothing: with a
// configured base block it serves, without one nothing does. A real
// profile named "default" is still selectable by name.
func TestDefaultSelectionSelectsNothing(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ActiveProvider = "default"
	cfg.LLM.URL = "https://base.example"
	cfg.LLM.Model = "base/model"
	if got := cfg.ActiveLLM(); got.URL != "https://base.example" {
		t.Errorf("ActiveLLM = %+v, want the base block", got)
	}
	if id := cfg.EffectiveProviderID(); id != "config" {
		t.Errorf("EffectiveProviderID = %q, want config", id)
	}
	// Even with a stored profile sharing the base label, resolving the
	// effective provider finds the base block that is serving.
	cfg.ProviderProfiles = map[string]ProviderProfile{
		"config": {URL: "https://stored.example", Model: "stored/model"},
	}
	if profile, _ := cfg.ProviderProfile(cfg.EffectiveProviderID()); profile.URL != "https://base.example" {
		t.Errorf("ProviderProfile(effective) = %q, want the serving base block", profile.URL)
	}

	cfg.ProviderProfiles = map[string]ProviderProfile{
		"default": {URL: "https://named.example", Model: "named/model"},
	}
	if got := cfg.ActiveLLM(); got.URL != "https://named.example" {
		t.Errorf("ActiveLLM = %+v, want the named default profile", got)
	}
	if id := cfg.EffectiveProviderID(); id != "default" {
		t.Errorf("EffectiveProviderID = %q, want default", id)
	}
}

func TestDefaultConfigLeavesCacheModeUnset(t *testing.T) {
	if got := DefaultConfig().LLM.PromptCacheMode; got != "" {
		t.Fatalf("default prompt cache mode = %q, want unset", got)
	}
}
