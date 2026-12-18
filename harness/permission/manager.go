package permission

import (
	"context"
	"sync"
	"time"

	"ceraa/harness/waiter"
)

// Manager parks permission requests until the owner answers. always holds
// the allow-always grants, keyed by scope plus tool: a grant is only ever
// honored for the exact actor and chat scope it was given in, so approving
// a tool in a private owner run never pre-approves it for a group member.
type Manager struct {
	waiter.Manager
	alwaysMu sync.Mutex
	always   map[string]bool
}

func NewManager() *Manager {
	return &Manager{Manager: *waiter.New(), always: make(map[string]bool)}
}

var Default = NewManager()

// defaultTimeout is how long a permission request waits before it fails.
const defaultTimeout = 5 * time.Minute

func alwaysKey(scope, toolName string) string { return scope + "\x00" + toolName }

// Create parks the request and waits for a decision, honoring allow-always
// in the unscoped (local owner) scope.
func (m *Manager) Create(parent context.Context, sessionID, requestID, toolName string, timeout time.Duration, ready func()) (string, error) {
	return m.CreateScoped(parent, sessionID, requestID, toolName, "", timeout, ready)
}

// CreateScoped is Create with an actor+chat scope: only a grant recorded
// for this exact scope short-circuits the prompt.
func (m *Manager) CreateScoped(parent context.Context, sessionID, requestID, toolName, scope string, timeout time.Duration, ready func()) (string, error) {
	if m.IsAlwaysAllowed(scope, toolName) {
		return "allowAlways", nil
	}
	return m.Manager.Wait(parent, sessionID, requestID, timeout, defaultTimeout, "permission", ready)
}

// CreateForced parks the request even when a grant exists. Member bash
// uses it: every command is owner-approved, allow-always never applies.
func (m *Manager) CreateForced(parent context.Context, sessionID, requestID string, timeout time.Duration, ready func()) (string, error) {
	return m.Manager.Wait(parent, sessionID, requestID, timeout, defaultTimeout, "permission", ready)
}

func (m *Manager) IsAlwaysAllowed(scope, toolName string) bool {
	m.alwaysMu.Lock()
	defer m.alwaysMu.Unlock()
	return m.always[alwaysKey(scope, toolName)]
}

func (m *Manager) AllowAlways(toolName string) { m.AllowAlwaysScoped("", toolName) }

func (m *Manager) AllowAlwaysScoped(scope, toolName string) {
	m.alwaysMu.Lock()
	defer m.alwaysMu.Unlock()
	m.always[alwaysKey(scope, toolName)] = true
}

func (m *Manager) ClearAlways(toolName string) { m.ClearAlwaysScoped("", toolName) }

func (m *Manager) ClearAlwaysScoped(scope, toolName string) {
	m.alwaysMu.Lock()
	defer m.alwaysMu.Unlock()
	delete(m.always, alwaysKey(scope, toolName))
}
