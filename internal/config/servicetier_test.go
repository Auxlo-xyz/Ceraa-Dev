package config

import "testing"

// The service tier travels with the profile: a profile alone is the
// provider (one struct, no conversion), so a tier with no cache TTL
// beside it survives on every surface, and a selected profile's tier
// is its own, never the base block's.
func TestProfileCarriesTheServiceTier(t *testing.T) {
	standalone := ProviderProfile{URL: "https://api.example", Model: "m", ServiceTier: "flex"}
	if LLMProvider(standalone).ServiceTier != "flex" {
		t.Fatalf("standalone ServiceTier = %q, want flex", standalone.ServiceTier)
	}
	cfg := DefaultConfig()
	cfg.LLM = LLMProvider{URL: "https://api.example", Model: "m", ServiceTier: "flex"}
	cfg.ActiveProvider = "work"
	cfg.ProviderProfiles = map[string]ProviderProfile{
		"work": {URL: "https://api.example", Model: "m", ServiceTier: "priority"},
	}
	if got := cfg.ActiveLLM().ServiceTier; got != "priority" {
		t.Fatalf("selected ServiceTier = %q, want priority", got)
	}
	cfg.ProviderProfiles["work"] = ProviderProfile{URL: "https://api.example", Model: "m"}
	if got := cfg.ActiveLLM().ServiceTier; got != "" {
		t.Fatalf("an unset profile tier inherited the base: %q", got)
	}
}
