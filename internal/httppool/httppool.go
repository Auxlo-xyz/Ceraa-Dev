// Package httppool is the one home for the process's outbound HTTP
// transports. A fresh http.Transport per call site (or per request) carries
// its own connection pool, TLS session cache and read/write buffers; every
// helper here hands back clients on ONE shared transport instead, tuned for
// the bot's shape (a handful of hosts, many concurrent callers), so the
// process carries a single pool rather than dozens.
package httppool

import (
	"net/http"
	"sync"
	"time"
)

var (
	once   sync.Once
	shared *http.Transport
	// defaultClient is Default with the shared transport. With hands back
	// thin clients that differ only in Timeout, which is client-level, so
	// those can be rebuilt per call without touching the pool.
	defaultClient *http.Client
)

func transport() *http.Transport {
	once.Do(func() {
		shared = http.DefaultTransport.(*http.Transport).Clone()
		// The bot talks to a handful of hosts (api.telegram.org, the
		// provider gateways) from many call sites at once; the stock
		// per-host idle cap of 2 recycles connections that another
		// caller would have reused a moment later.
		shared.MaxIdleConns = 64
		shared.MaxIdleConnsPerHost = 8
		defaultClient = &http.Client{Transport: shared}
	})
	return shared
}

// Transport returns the process's shared outbound transport.
func Transport() *http.Transport { return transport() }

// Default returns a client with no overall timeout on the shared transport.
// Callers that need a ceiling pass context.WithTimeout per call.
func Default() *http.Client {
	transport()
	return defaultClient
}

// With returns a client with an overall timeout of d on the shared
// transport. The client struct is disposable; the pool is not, which is the
// point: a per-call client costs a handful of words, a per-call transport
// costs its own connection pool and TLS session cache.
func With(timeout time.Duration) *http.Client {
	return &http.Client{Transport: transport(), Timeout: timeout}
}

// NoRedirect clones client with redirects refused: the 3xx response is
// returned as-is instead of followed. Credential-bearing requests (token
// refresh, device grants, catalogue reads with a bearer) use it, because
// Go strips only the headers it knows on a cross-host hop and replays
// the body on 307/308, so following one hands the grant to whoever the
// redirect names. The caller's client is never mutated.
func NoRedirect(client *http.Client) *http.Client {
	if client == nil {
		client = Default()
	}
	clone := *client
	clone.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone
}
