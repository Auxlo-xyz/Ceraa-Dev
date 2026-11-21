package llm

import (
	"net/http"
	"sync"
	"time"
)

// transportPool memoizes streaming transports by (shape, header idle window).
//
// llm.New used to clone a fresh transport per call, and the runner builds a
// client on every step, so every step carried its own connection pool: HTTP/2
// reader goroutines and idle connections from abandoned pools stayed parked
// for the life of the process. Pooling by the two values that actually shape
// the transport keeps the per-config semantics while bounding the pool to a
// handful of entries; connections that do linger close on the cloned
// defaults (IdleConnTimeout 90s) instead of never.
//
// The opencode shape is keyed separately: it swaps the dial layer for the
// CLI-shaped handshake and keeps HTTP/2 off, and must never be served to a
// plain provider.

type transportKey struct {
	shape string
	idle  int64 // nanoseconds, so the key stays comparable
}

var transportPool sync.Map // transportKey -> *http.Transport

// PooledTransport returns the shared transport of the given shape. idle is
// the response-header window; 0 leaves it unset, matching
// http.DefaultTransport.
func PooledTransport(opencode bool, idle time.Duration) *http.Transport {
	key := transportKey{idle: int64(idle)}
	if opencode {
		key.shape = "opencode"
	}
	if v, ok := transportPool.Load(key); ok {
		return v.(*http.Transport)
	}
	var tr *http.Transport
	if opencode {
		tr = OpenCodeHTTPTransport(idle)
	} else {
		tr = idleTimeoutTransport(idle).(*http.Transport)
	}
	v, _ := transportPool.LoadOrStore(key, tr)
	return v.(*http.Transport)
}
