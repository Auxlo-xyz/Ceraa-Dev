package permission

import (
	"context"
	"strings"
	"sync"
	"time"

	"ceraa/harness/waiter"
	"ceraa/internal/auditlog"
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

// SeedAlwaysScoped restores a persisted grant at boot without an audit
// record: the grant was audited when it was made, and re-recording it on
// every start would bury real changes under boot noise.
func (m *Manager) SeedAlwaysScoped(scope, toolName string) {
	m.alwaysMu.Lock()
	defer m.alwaysMu.Unlock()
	m.always[alwaysKey(scope, toolName)] = true
}

func (m *Manager) AllowAlwaysScoped(scope, toolName string) {
	m.alwaysMu.Lock()
	already := m.always[alwaysKey(scope, toolName)]
	m.always[alwaysKey(scope, toolName)] = true
	m.alwaysMu.Unlock()
	if !already {
		auditGrant(scope, toolName, "granted")
	}
}

func (m *Manager) ClearAlways(toolName string) { m.ClearAlwaysScoped("", toolName) }

func (m *Manager) ClearAlwaysScoped(scope, toolName string) {
	m.alwaysMu.Lock()
	_, existed := m.always[alwaysKey(scope, toolName)]
	delete(m.always, alwaysKey(scope, toolName))
	m.alwaysMu.Unlock()
	if existed {
		auditGrant(scope, toolName, "revoked")
	}
}

// auditGrant records an allow-always grant change. The scope encodes the
// actor and chat it binds (u<user>:c<chat>); the empty scope is the local
// owner's. A standing grant is exactly the kind of quiet privilege change
// an audit log exists to surface.
func auditGrant(scope, toolName, outcome string) {
	ev := auditlog.Event{
		Type:    "permission.grant_changed",
		Actor:   auditlog.Actor{ID: "local", Role: "owner", Source: "permission"},
		Tool:    toolName,
		Outcome: outcome,
		Detail:  map[string]string{"grant_scope": scope},
	}
	if user, chat, ok := strings.Cut(scope, ":c"); ok && strings.HasPrefix(user, "u") {
		ev.Actor.ID = strings.TrimPrefix(user, "u")
		ev.Actor.Source = "telegram"
		ev.ChatID = chat
		if strings.HasPrefix(chat, "-") {
			ev.Scope = "telegram-group:" + chat
		} else {
			ev.Scope = "owner"
		}
	}
	auditlog.RecordBestEffort(ev)
}
