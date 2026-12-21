// Package authstore carries the credential primitives the auth packages
// held as near-identical copies: a JSON record store over the encrypted
// secret store, an expiry check with a grace skew, and the
// first-non-empty picker.
//
// Nothing here talks to a provider. The owning package keeps its own
// record type, error codes and endpoints; this package only stores,
// loads, deletes and judges.
package authstore

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ceraa/internal/secret"
)

// Store is one JSON record in the encrypted secret store, under one key.
// The record type is the owning package's own; nothing here reads its
// fields.
type Store[T any] struct {
	Key string
}

// Save encodes the record as JSON and stores it.
func (s Store[T]) Save(value T) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("auth store: encode: %w", err)
	}
	return secret.Set(s.Key, string(encoded))
}

// Load reads the record. A missing key returns (zero, false, nil); a
// present but unreadable record returns the decode error.
func (s Store[T]) Load() (T, bool, error) {
	var zero T
	value, err := secret.Get(s.Key)
	if err != nil || value == "" {
		return zero, false, nil
	}
	var out T
	if err := json.Unmarshal([]byte(value), &out); err != nil {
		return zero, false, fmt.Errorf("auth store: decode: %w", err)
	}
	return out, true, nil
}

// Delete removes the record.
func (s Store[T]) Delete() error {
	return secret.Delete(s.Key)
}

// ExpiredWithin reports whether expiresAt has passed, with skew as grace:
// a token inside the skew window is already treated as dead, so a request
// never rides a token that dies mid-flight.
func ExpiredWithin(expiresAt time.Time, now time.Time, skew time.Duration) bool {
	return !expiresAt.After(now.Add(skew))
}

// FirstNonEmpty returns the first value that is not the empty string.
func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// FirstNonEmptyTrimmed returns the first value that is not blank, with
// surrounding whitespace removed. This is the form the provider auth
// packages each held as a private copy: token types and endpoints read
// from a stored credential or a token response are trimmed before use,
// and a whitespace-only value counts as absent.
func FirstNonEmptyTrimmed(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
