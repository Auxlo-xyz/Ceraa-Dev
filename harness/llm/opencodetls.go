package llm

import (
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"os"
	"strings"
	"time"
)

// IsOpenCodeBase reports whether a provider base URL is the Zen gateway.
func IsOpenCodeBase(base string) bool {
	return strings.Contains(base, "opencode.ai")
}

// OpenCodeHTTPTransport builds the transport for Zen gateway requests: the
// idle-timeout rules of the ordinary streaming transport, with the dial layer
// swapped for the CLI-shaped handshake.
func OpenCodeHTTPTransport(idle time.Duration) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialTLSContext = OpenCodeDialTLSContext
	tr.ForceAttemptHTTP2 = false
	if idle > 0 {
		tr.ResponseHeaderTimeout = idle
	}
	return tr
}

// OpenCodeProjectID derives the stable per-install project label the gateway
// sees in x-opencode-project. The real CLI sends the hash of its worktree; a
// Ceraa install has no worktree, so the install host is hashed instead.
func OpenCodeProjectID() string {
	name, _ := os.Hostname()
	sum := sha1.Sum([]byte("ceraa-opencode-project\x00" + name))
	return hex.EncodeToString(sum[:])
}
