// Package pastebackauth is the one guarded phase machine behind the
// paste-back login flows (claudeauth, deepseekauth). Each flow kept
// its own copy of the same eight phases with no lock and no phase
// guard in Exchange, so a cancelled or failed attempt could still be
// exchanged and commit a grant. The machine owns the transitions;
// providers own the network and storage between them.
package pastebackauth

import "sync"

// Phase names shared by every paste-back flow. The waiting phase is
// provider-specific (waiting-code, waiting-browser) and is named at
// construction; every other phase is common vocabulary.
type Phase string

const (
	PhaseInitializing Phase = "initializing"
	PhaseExchanging   Phase = "exchanging"
	PhaseCommitting   Phase = "committing"
	PhaseSucceeded    Phase = "succeeded"
	PhaseCancelled    Phase = "cancelled"
	PhaseExpired      Phase = "expired"
	PhaseFailed       Phase = "failed"
)

// IsTerminal reports whether the attempt has reached an end phase.
func (p Phase) IsTerminal() bool {
	switch p {
	case PhaseSucceeded, PhaseCancelled, PhaseExpired, PhaseFailed:
		return true
	}
	return false
}

// Machine is one login attempt's phase state. All transitions are
// guarded and atomic: Exchange may begin only from waiting, Cancel
// only from waiting, and terminal phases (succeeded, cancelled,
// expired, failed) admit no further transition. A cancel racing an
// exchange therefore wins or loses whole, never both.
type Machine struct {
	mu        sync.Mutex
	waiting   Phase
	phase     Phase
	committed bool
}

// New starts an attempt in its provider's waiting phase.
func New(waiting Phase) *Machine {
	return &Machine{waiting: waiting, phase: waiting}
}

// Phase reports where the attempt stands.
func (m *Machine) Phase() Phase {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.phase
}

// Committed reports whether a grant was committed.
func (m *Machine) Committed() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.committed
}

// Waiting reports whether the attempt is still exchangeable or
// cancellable.
func (m *Machine) Waiting() bool { return m.Phase() == m.waiting }

// BeginExchange claims the waiting attempt for exchange. It returns
// false for a cancelled, failed, expired, succeeded, or already
// exchanging attempt: none of those may exchange, ever.
func (m *Machine) BeginExchange() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.committed || m.phase != m.waiting {
		return false
	}
	m.phase = PhaseExchanging
	return true
}

// Cancel claims a waiting attempt as cancelled. A committed or
// already-exchanging attempt cannot be cancelled.
func (m *Machine) Cancel() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.committed || m.phase != m.waiting {
		return false
	}
	m.phase = PhaseCancelled
	return true
}

// Expire moves a waiting or exchanging attempt to expired.
func (m *Machine) Expire() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phase != m.waiting && m.phase != PhaseExchanging {
		return false
	}
	m.phase = PhaseExpired
	return true
}

// BeginCommit moves an exchanging attempt to committing.
func (m *Machine) BeginCommit() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phase != PhaseExchanging {
		return false
	}
	m.phase = PhaseCommitting
	return true
}

// Fail moves an exchanging or committing attempt to failed. A failed
// attempt cannot be re-exchanged.
func (m *Machine) Fail() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phase != PhaseExchanging && m.phase != PhaseCommitting {
		return false
	}
	m.phase = PhaseFailed
	return true
}

// Succeed commits a committing attempt.
func (m *Machine) Succeed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phase != PhaseCommitting {
		return false
	}
	m.committed = true
	m.phase = PhaseSucceeded
	return true
}
