package verify

// secret.go is the credential-shaped value list, and the masking of what it
// finds.
//
// The list is harness/redact's, not a restatement of it. The redactor knows
// what a credential looks like because it exists to remove them, and a
// scanner that disagreed with the redactor about that would be a bug waiting
// to happen. With the table behind redact's exports there is one compiled
// copy in the process and the two cannot drift apart at all.
//
// The masking is the redactor's form, character for character, so a finding
// that quotes a masked credential looks the same in both places. A finding
// that quotes a credential in full is the one place Ceraa's own redaction
// guarantee would be defeated, so the value never leaves this package in the
// clear.

import "ceraa/harness/redact"

// SecretPattern is one credential shape.
type SecretPattern = redact.Pattern

// DefaultSecretPatterns is the credential-shaped value list, shared with the
// redactor. It is a table and not state: the policy reads it and never
// writes it.
var DefaultSecretPatterns = redact.DefaultPatterns()

// SecretMatch is one credential-shaped value found in a response.
type SecretMatch struct {
	// Pattern is the name of the shape that matched.
	Pattern string
	// Masked is the credential as it may be shown: its length and nothing
	// else. The value itself is never carried out of this package.
	Masked string
}

// FindSecret scans text for a credential-shaped value and returns the first
// match in pattern order.
//
// The order is the table order, so the answer never depends on which shape
// happens to be examined first.
func FindSecret(text string) (SecretMatch, bool) {
	name, masked, ok := redact.FindFirst(text)
	if !ok {
		return SecretMatch{}, false
	}
	return SecretMatch{Pattern: name, Masked: masked}, true
}

// MaskValue renders a credential as it may be shown: its length and nothing
// else. The form is the redactor's, character for character, so a masked
// value looks the same wherever it is read.
func MaskValue(value string) string {
	return redact.Mask(value)
}

// MaskSecrets masks every credential-shaped value in a text. The context
// around a value is kept: "api_key=«redacted 16 chars»" tells a reader that
// a credential was found and where, which "«redacted 25 chars»" does not.
func MaskSecrets(text string) string {
	return redact.MaskAll(text)
}
