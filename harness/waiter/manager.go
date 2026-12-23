// Package waiter is the shared core of the ask-and-wait surfaces: permission
// prompts and questions both park a waiter keyed by session and request,
// deliver the answer through a buffered channel, and bound the wait by the
// parent context, the timeout, or an answer. Each surface embeds
// waiter.Manager and keeps its own defaults and decision shape.
package waiter

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

type Manager struct {
	mu      sync.Mutex
	pending map[string]chan string
}

func New() *Manager {
	return &Manager{pending: make(map[string]chan string)}
}

func Key(sessionID, requestID string) string { return sessionID + ":" + requestID }

// ErrDuplicateWaiter reports a second wait registered under a key that
// already has a waiter parked.
var ErrDuplicateWaiter = errors.New("that request is already waiting for an answer")

// ErrTimeout marks a wait that ran out of time, so callers classify it by
// identity rather than by matching the plain wording shown to the user.
var ErrTimeout = errors.New("wait timed out")

type timeoutError struct{ msg string }

func (e timeoutError) Error() string { return e.msg }
func (e timeoutError) Is(target error) bool {
	return target == ErrTimeout
}

// Wait registers a waiter under sessionID:requestID, calls ready once it is
// registered, and blocks until an answer, parent cancellation, or the
// timeout. A timeout at or below zero falls back to defaultTimeout. kind
// names the surface for callers; the timeout error itself is plain.
// The waiter is removed before Wait returns.
func (m *Manager) Wait(parent context.Context, sessionID, requestID string, timeout, defaultTimeout time.Duration, kind string, ready func()) (string, error) {
	ch := make(chan string, 1)
	k := Key(sessionID, requestID)
	m.mu.Lock()
	if _, exists := m.pending[k]; exists {
		// A second wait on the same key used to overwrite the first
		// registration, and the first waiter's deferred delete then
		// removed the second's: one answer delivered to the wrong
		// waiter, the other parked until timeout. Reject instead.
		m.mu.Unlock()
		return "", ErrDuplicateWaiter
	}
	m.pending[k] = ch
	m.mu.Unlock()
	if ready != nil {
		ready()
	}
	defer func() {
		m.mu.Lock()
		if m.pending[k] == ch {
			delete(m.pending, k)
		}
		m.mu.Unlock()
	}()
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	select {
	case answer := <-ch:
		return answer, nil
	case <-parent.Done():
		return "", parent.Err()
	case <-time.After(timeout):
		if kind == "question" {
			return "", timeoutError{fmt.Sprintf("no answer within %s, so I am moving on without one", friendlyWait(timeout))}
		}
		return "", timeoutError{fmt.Sprintf("no answer within %s, so that did not run", friendlyWait(timeout))}
	}
}

// friendlyWait says a wait bound the way a person would: 5 minutes,
// an hour, not a Go duration like 5m0s.
func friendlyWait(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		if d == time.Hour {
			return "an hour"
		}
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	case d >= time.Minute && d%time.Minute == 0:
		if d == time.Minute {
			return "a minute"
		}
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	case d >= time.Second:
		return fmt.Sprintf("%d seconds", int(d.Round(time.Second)/time.Second))
	default:
		return "a moment"
	}
}

// Answer delivers the decision to the pending waiter. It reports false when
// no waiter is parked under the session and request, or when the waiter
// already resolved.
func (m *Manager) Answer(sessionID, requestID, answer string) bool {
	m.mu.Lock()
	ch, ok := m.pending[Key(sessionID, requestID)]
	m.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- answer:
		return true
	default:
		return false
	}
}

// Pending lists the request IDs parked for a session, sorted.
func (m *Manager) Pending(sessionID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := sessionID + ":"
	out := []string{}
	for k := range m.pending {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			out = append(out, k[len(prefix):])
		}
	}
	sort.Strings(out)
	return out
}

// IsPending reports whether a waiter is parked under the session and request.
func (m *Manager) IsPending(sessionID, requestID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.pending[Key(sessionID, requestID)]
	return ok
}
