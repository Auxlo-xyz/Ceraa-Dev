package permission

import (
	"context"
	"sync"
	"time"

	"ceraa/harness/waiter"
)

// Manager parks permission requests until the owner answers. always holds
// the tools marked allow-always; those never park.
type Manager struct {
	waiter.Manager
	alwaysMu sync.Mutex
	always   map[string]map[string]bool
}

func NewManager() *Manager {
	return &Manager{Manager: *waiter.New(), always: make(map[string]map[string]bool)}
}

var Default = NewManager()

// defaultTimeout is how long a permission request waits before it fails.
const defaultTimeout = 5 * time.Minute

// Create parks the request and waits for a decision, honoring allow-always.
// A timeout at or below zero falls back to defaultTimeout.
func (m *Manager) Create(parent context.Context, sessionID, requestID, toolName string, timeout time.Duration, ready func()) (string, error) {
	m.alwaysMu.Lock()
	allowed := m.always[toolName]["allowAlways"]
	m.alwaysMu.Unlock()
	if allowed {
		return "allowAlways", nil
	}
	return m.Manager.Wait(parent, sessionID, requestID, timeout, defaultTimeout, "permission", ready)
}

func (m *Manager) AllowAlways(toolName string) {
	m.alwaysMu.Lock()
	defer m.alwaysMu.Unlock()
	if m.always[toolName] == nil {
		m.always[toolName] = make(map[string]bool)
	}
	m.always[toolName]["allowAlways"] = true
}

func (m *Manager) ClearAlways(toolName string) {
	m.alwaysMu.Lock()
	defer m.alwaysMu.Unlock()
	delete(m.always, toolName)
}
