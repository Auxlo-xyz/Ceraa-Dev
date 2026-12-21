package llm

import (
	"net/http"
	"sync"
	"time"
)

// transportPool memoizes streaming transports by header idle window.
//
// llm.New used to clone a fresh transport per call, and the runner builds a
// client on every step, so every step carried its own connection pool: HTTP/2
// reader goroutines and idle connections from abandoned pools stayed parked
// for the life of the process. Pooling by the one value that shapes the
// transport keeps the per-config semantics while bounding the pool to a
// handful of entries; connections that do linger close on the cloned
// defaults (IdleConnTimeout 90s) instead of never. Every provider, Zen
// included, shares this standard TLS transport.

var transportPool sync.Map // time.Duration -> *http.Transport

// PooledTransport returns the shared transport for the given response-header
// idle window; 0 leaves it unset, matching http.DefaultTransport.
func PooledTransport(idle time.Duration) *http.Transport {
	if v, ok := transportPool.Load(idle); ok {
		return v.(*http.Transport)
	}
	tr := idleTimeoutTransport(idle).(*http.Transport)
	v, _ := transportPool.LoadOrStore(idle, tr)
	return v.(*http.Transport)
}
