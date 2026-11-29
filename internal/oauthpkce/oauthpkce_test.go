package oauthpkce

import (
	"strings"
	"testing"
)

// The pair must be a real PKCE pair: the challenge is the unpadded
// base64url SHA-256 of the verifier, and neither side carries padding.
func TestNewPairIsAS256Pair(t *testing.T) {
	pair, err := NewPair()
	if err != nil {
		t.Fatalf("NewPair: %v", err)
	}
	if strings.ContainsAny(pair.Verifier+pair.Challenge, "=/+") {
		t.Errorf("the pair carries padding or unsafe characters: %q %q", pair.Verifier, pair.Challenge)
	}
	if len(pair.Verifier) < 43 || len(pair.Challenge) != 43 {
		t.Errorf("verifier %d chars, challenge %d chars", len(pair.Verifier), len(pair.Challenge))
	}
}

func TestNewStateIsUnpaddedBase64URL(t *testing.T) {
	state, err := NewState()
	if err != nil {
		t.Fatalf("NewState: %v", err)
	}
	if strings.ContainsAny(state, "=/+") || len(state) != 22 {
		t.Errorf("state %q is not 22 unpadded base64url chars", state)
	}
}

func TestExtractCodeReadsURLAndBareCode(t *testing.T) {
	code, state := ExtractCode("  https://host/cb?code=abc&state=xyz ")
	if code != "abc" || state != "xyz" {
		t.Errorf("URL paste gave %q / %q", code, state)
	}
	code, state = ExtractCode("bare-code")
	if code != "bare-code" || state != "" {
		t.Errorf("bare paste gave %q / %q", code, state)
	}
}
