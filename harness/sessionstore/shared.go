package sessionstore

import "sync"

var (
	sharedOnce sync.Once
	shared     *Store
	sharedErr  error
)

// Shared returns the process-wide store for sessionFile. The daemon opens
// the same database from several handlers, once per run; one shared store
// keeps one transcript cache instead of pinning a fresh copy of every
// session each handler touches. Callers that need an isolated store (tests,
// one-shot CLIs) keep New.
func Shared(sessionFile string) (*Store, error) {
	sharedOnce.Do(func() {
		shared, sharedErr = New(sessionFile)
	})
	if sharedErr != nil {
		return nil, sharedErr
	}
	return shared, nil
}
