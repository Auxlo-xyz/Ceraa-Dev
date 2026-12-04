package config

import (
	"strings"
	"testing"
)

func TestSecretPassthrough(t *testing.T) {
	SecretResolver = nil
	defer func() { SecretResolver = nil }()
	// A plaintext value survives with no resolver wired at all.
	if got := Secret("sk-live-abc123"); got != "sk-live-abc123" {
		t.Fatalf("plaintext changed: %q", got)
	}
}

func TestSecretRefResolution(t *testing.T) {
	SecretResolver = func(name string) (string, bool) {
		if name == "llm.api_key" {
			return "sk-live-abc123", true
		}
		return "", false
	}
	defer func() { SecretResolver = nil }()

	if got := Secret("$secret:llm.api_key"); got != "sk-live-abc123" {
		t.Fatalf("ref did not resolve: %q", got)
	}
	// Whitespace around the reference must not break the match.
	if got := Secret(" $secret:llm.api_key "); got != "sk-live-abc123" {
		t.Fatalf("padded ref did not resolve: %q", got)
	}
	// A name nothing holds resolves empty: fail closed.
	if got := Secret("$secret:missing"); got != "" {
		t.Fatalf("missing ref should resolve empty: %q", got)
	}
	// A bare prefix with no name resolves empty.
	if got := Secret("$secret:"); got != "" {
		t.Fatalf("bare prefix should resolve empty: %q", got)
	}
}

func TestSecretNilResolver(t *testing.T) {
	SecretResolver = nil
	defer func() { SecretResolver = nil }()
	if got := Secret("$secret:llm.api_key"); got != "" {
		t.Fatalf("nil resolver should resolve empty: %q", got)
	}
}

func TestIsSecretRef(t *testing.T) {
	if !IsSecretRef("$secret:telegram.bot_token") {
		t.Fatal("reference not recognised")
	}
	if IsSecretRef("sk-live-abc123") {
		t.Fatal("plaintext recognised as reference")
	}
	if IsSecretRef("$fazeless:string") {
		t.Fatal("non-prefix string recognised as reference")
	}
	if !strings.HasPrefix("$secret:x", SecretPrefix) {
		t.Fatal("prefix constant drifted")
	}
}
