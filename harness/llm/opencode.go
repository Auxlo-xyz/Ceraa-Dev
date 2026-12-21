package llm

import (
	"crypto/sha1"
	"encoding/hex"
	"os"
)

// OpenCodeProjectID derives the stable per-install project label the gateway
// sees in x-opencode-project. The real CLI sends the hash of its worktree; a
// Ceraa install has no worktree, so the install host is hashed instead.
//
// Zen requests use the standard pooled TLS transport like every other
// provider: the CLI-shaped uTLS handshake that used to special-case this
// gateway was retired with the utls and brotli dependencies.
func OpenCodeProjectID() string {
	name, _ := os.Hostname()
	sum := sha1.Sum([]byte("ceraa-opencode-project\x00" + name))
	return hex.EncodeToString(sum[:])
}
