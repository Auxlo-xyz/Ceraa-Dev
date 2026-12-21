package config

import "testing"

// An env-configured provider wins over a named profile selected in the
// file. It used to fold into an unselected profile while runs kept
// using the file profile, with no warning: the operator set
// CERAA_API_URL and nothing changed.
func TestEnvProviderWinsOverNamedProfile(t *testing.T) {
	t.Setenv("CERAA_API_URL", "https://env.example/v1")
	t.Setenv("CERAA_MODEL", "env-model")
	t.Setenv("CERAA_PROVIDER", "")
	cfg := DefaultConfig()
	cfg.ProviderProfiles["named"] = ProviderProfile{URL: "https://file.example/v1", Model: "file-model"}
	cfg.ActiveProvider = "named"
	applyEnv(cfg)
	cfg.MigrateLegacyProvider()
	active, ok := cfg.ProviderProfile(cfg.ActiveProvider)
	if !ok {
		t.Fatalf("active provider %q has no profile", cfg.ActiveProvider)
	}
	if active.URL != "https://env.example/v1" || active.Model != "env-model" {
		t.Fatalf("env provider did not win: url=%q model=%q active=%q", active.URL, active.Model, cfg.ActiveProvider)
	}
}

// An explicit CERAA_PROVIDER pin outranks the env endpoint.
func TestEnvProviderPinOutranksEnvEndpoint(t *testing.T) {
	t.Setenv("CERAA_API_URL", "https://env.example/v1")
	t.Setenv("CERAA_PROVIDER", "named")
	cfg := DefaultConfig()
	cfg.ProviderProfiles["named"] = ProviderProfile{URL: "https://file.example/v1", Model: "file-model"}
	applyEnv(cfg)
	cfg.MigrateLegacyProvider()
	if cfg.ActiveProvider != "named" {
		t.Fatalf("ActiveProvider = %q, want the CERAA_PROVIDER pin", cfg.ActiveProvider)
	}
	if active, _ := cfg.ProviderProfile(cfg.ActiveProvider); active.URL != "https://file.example/v1" {
		t.Fatalf("pinned profile did not serve: url=%q", active.URL)
	}
}
