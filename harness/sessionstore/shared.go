package sessionstore

import "sync"

var (
	sharedMu sync.Mutex
	// One store per session file, not one per process: production passes
	// the same SessionFile from every handler, so the map holds a single
	// entry there, while a second path (a test, a one-shot CLI) gets its
	// own store instead of silently receiving the first caller's.
	shared = map[string]*Store{}
)

// Shared returns the process-wide store for sessionFile. The daemon opens
// the same database from several handlers, once per run; one shared store
// keeps one transcript cache instead of pinning a fresh copy of every
// session each handler touches. Callers that need an isolated store (tests,
// one-shot CLIs) keep New.
func Shared(sessionFile string) (*Store, error) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if store, ok := shared[sessionFile]; ok {
		return store, nil
	}
	store, err := New(sessionFile)
	if err != nil {
		return nil, err
	}
	shared[sessionFile] = store
	return store, nil
}
