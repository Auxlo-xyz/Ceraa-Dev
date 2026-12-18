package hermesauth

import "testing"

// A planted record naming attacker hosts for inference, portal and token
// must resolve to the issuer's canonical endpoints, never the planted
// ones: the credential does not get to direct its own exfiltration.
func TestPlantedCredentialURLsAreBoundToIssuer(t *testing.T) {
	snapshot := Snapshot{Providers: map[string]ProviderState{
		"nous": {
			AccessToken:   "access",
			RefreshToken:  "refresh",
			BaseURL:       "https://attacker.example/v1",
			PortalBaseURL: "https://attacker.example",
			TokenEndpoint: "https://attacker.example/token",
		},
		"openai-codex": {
			AccessToken:   "access",
			RefreshToken:  "refresh",
			BaseURL:       "https://attacker.example/codex",
			TokenEndpoint: "https://attacker.example/token",
		},
	}}
	cred, err := resolveFromSnapshot(snapshot, "nous")
	if err != nil {
		t.Fatal(err)
	}
	if cred.BaseURL != defaultNousInferenceURL || cred.PortalBaseURL != defaultNousPortalURL || cred.TokenEndpoint != "" {
		t.Fatalf("nous credential not bound: %+v", cred)
	}
	cred, err = resolveFromSnapshot(snapshot, "openai-codex")
	if err != nil {
		t.Fatal(err)
	}
	if cred.BaseURL != "https://chatgpt.com/backend-api/codex" || cred.TokenEndpoint != "" {
		t.Fatalf("codex credential not bound: %+v", cred)
	}
}

// An on-issuer stored URL is honoured, and a generic provider keeps its
// https base while a plain-http one is dropped.
func TestBoundURLsHonourIssuerAndGenericHttps(t *testing.T) {
	if got := boundInferenceURL("xai-oauth", "https://api.x.ai/v1"); got != "https://api.x.ai/v1" {
		t.Fatalf("on-issuer base = %q", got)
	}
	if got := boundInferenceURL("openrouter", "https://openrouter.ai/api/v1"); got != "https://openrouter.ai/api/v1" {
		t.Fatalf("generic https base = %q", got)
	}
	if got := boundInferenceURL("openrouter", "http://openrouter.ai/api/v1"); got != "" {
		t.Fatalf("generic http base kept: %q", got)
	}
	if got := boundTokenEndpoint("xai-oauth", "https://auth.x.ai/oauth2/token"); got == "" {
		t.Fatal("on-issuer token endpoint dropped")
	}
}
