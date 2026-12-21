package config

import "testing"

// The service tier travels the same path as the cache settings: profile onto
// base, and profile into a standalone provider.
func TestProfileMergeCarriesTheServiceTier(t *testing.T) {
	base := LLMProvider{URL: "https://api.example", Model: "m"}
	merged := mergeProfile(base, ProviderProfile{URL: "https://api.example", Model: "m", ServiceTier: "priority"})
	if merged.ServiceTier != "priority" {
		t.Fatalf("merged ServiceTier = %q, want priority", merged.ServiceTier)
	}
	// A profile alone is the provider (one struct, no conversion), so a
	// tier with no cache TTL beside it survives on every surface.
	standalone := ProviderProfile{URL: "https://api.example", Model: "m", ServiceTier: "flex"}
	if LLMProvider(standalone).ServiceTier != "flex" {
		t.Fatalf("standalone ServiceTier = %q, want flex", standalone.ServiceTier)
	}
	kept := mergeProfile(LLMProvider{URL: "https://api.example", Model: "m", ServiceTier: "flex"}, ProviderProfile{URL: "https://api.example", Model: "m"})
	if kept.ServiceTier != "flex" {
		t.Fatalf("an unset profile tier overrode the base: %q", kept.ServiceTier)
	}
}
