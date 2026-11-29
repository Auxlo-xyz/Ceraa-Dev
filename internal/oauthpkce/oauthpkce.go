// Package oauthpkce carries the browser-login primitives the three
// paste-back providers (Claude, DeepSeek, Gemini) held as near-identical
// copies: a PKCE verifier and its S256 challenge, a state nonce, and the
// code and state extraction from what the operator pasted.
//
// Nothing here talks to a provider. The packages that use it own their
// endpoints, headers and error types; they call NewPair and NewState and
// wrap any failure in their own typed error.
package oauthpkce

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"
)

// Pair is a PKCE verifier and its S256 challenge.
type Pair struct {
	Verifier  string
	Challenge string
}

// NewPair draws a PKCE verifier and its S256 challenge. The verifier is 32
// raw bytes of crypto randomness, base64url-encoded without padding: the
// shape every provider here has always sent.
func NewPair() (Pair, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Pair{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	return Pair{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}, nil
}

// NewState draws a state nonce: 16 raw bytes, base64url-encoded without
// padding. Gemini keeps its hex-encoded state, which is its own historical
// shape; new flows should use this one.
func NewState() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// ExtractCode accepts what the operator pasted: the whole callback URL from
// the browser address bar, or the bare code. A full URL also yields its
// state for the round-trip check; a bare code carries none, which is
// accepted with the check skipped rather than failing a careful paste.
func ExtractCode(pasted string) (code, state string) {
	trimmed := strings.TrimSpace(pasted)
	if parsed, err := url.Parse(trimmed); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		return parsed.Query().Get("code"), parsed.Query().Get("state")
	}
	return trimmed, ""
}
