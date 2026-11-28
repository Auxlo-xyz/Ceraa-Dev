package question

import (
	"context"
	"time"

	"ceraa/harness/waiter"
)

// Manager parks questions until the owner answers.
type Manager struct {
	waiter.Manager
}

// DefaultTimeout is how long a question waits for a human to answer.
//
// An hour, because a question is asked mid-run and the run holds its turn
// until the answer arrives: a timeout shorter than the time it takes the
// owner to look at their phone fails the run for no reason. There is no
// run-level deadline above it, so the wait is bounded only by this and by
// /stop.
const DefaultTimeout = time.Hour

func NewManager() *Manager {
	return &Manager{Manager: *waiter.New()}
}

var Default = NewManager()

func (m *Manager) Create(sessionID, requestID, question string, options []string, timeout time.Duration) (string, error) {
	return m.CreateWithContext(context.Background(), sessionID, requestID, question, options, timeout, nil)
}

func (m *Manager) CreateWithReady(sessionID, requestID string, timeout time.Duration, ready func()) (string, error) {
	return m.CreateWithContext(context.Background(), sessionID, requestID, "", nil, timeout, ready)
}

// CreateWithContext parks the question and waits for the answer. A timeout
// at or below zero falls back to DefaultTimeout.
func (m *Manager) CreateWithContext(parent context.Context, sessionID, requestID, question string, options []string, timeout time.Duration, ready func()) (string, error) {
	return m.Manager.Wait(parent, sessionID, requestID, timeout, DefaultTimeout, "question", ready)
}
