package recon

import (
	"sync"
)

// BoundedState is the run bookkeeping the recon runners share: requests
// fired against a ceiling, requests the scope refused, the reason a run
// stopped early, and a bounded error list. Nuclei template runs, the
// discovery sweep, and the port scan all embed it and keep their own
// results behind their own mutex.
type BoundedState struct {
	mu       sync.Mutex
	requests int
	refused  int
	stopped  string
	errors   []string
	// MaxErrors bounds the error list. Zero means the default of 10.
	MaxErrors int
	// stopSignal is closed once, when the run is told to stop, for the
	// runners whose feed loop waits on it.
	stopSignal chan struct{}
	stopOnce   sync.Once
}

// NewBoundedState builds a state whose error list is capped at maxErrors.
// Zero or less means the default of 10.
func NewBoundedState(maxErrors int) *BoundedState {
	if maxErrors <= 0 {
		maxErrors = 10
	}
	return &BoundedState{MaxErrors: maxErrors, stopSignal: make(chan struct{})}
}

// ReserveRequest takes a slot from the request ceiling, so two workers
// cannot both see room for the last request and fire it twice.
func (s *BoundedState) ReserveRequest(max int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests >= max {
		return false
	}
	s.requests++
	return true
}

// ReleaseRequest gives a slot back when the request was not sent.
func (s *BoundedState) ReleaseRequest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests > 0 {
		s.requests--
	}
}

// RecordRefused counts a request the scope refused before anything went out.
func (s *BoundedState) RecordRefused() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused++
}

// AddError records a bounded error. A run that fails on every path would
// otherwise fill the report with its own failures.
func (s *BoundedState) AddError(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errors) >= s.MaxErrors {
		return
	}
	s.errors = append(s.errors, message)
}

// SetStopped records why the run ended early, first reason wins, and
// closes the stop channel so a waiting feed loop wakes up.
func (s *BoundedState) SetStopped(reason string) {
	s.mu.Lock()
	if s.stopped == "" {
		s.stopped = reason
	}
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stopSignal) })
}

// StopSignal is the channel closed when the run is told to stop.
func (s *BoundedState) StopSignal() <-chan struct{} {
	return s.stopSignal
}

// IsStopped reports whether the run was told to stop.
func (s *BoundedState) IsStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped != ""
}

// StoppedReason returns why the run ended early.
func (s *BoundedState) StoppedReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// RequestCount returns how many requests went out.
func (s *BoundedState) RequestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// RefusedCount returns how many requests the scope refused.
func (s *BoundedState) RefusedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused
}

// ErrorSnapshot returns the errors so far.
func (s *BoundedState) ErrorSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.errors))
	copy(out, s.errors)
	return out
}
