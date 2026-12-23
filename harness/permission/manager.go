package permission

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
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
//
// Every request also mints an approval receipt: approval.requested and
// approval.decided audit events under one durable receipt id, naming the
// requester, the redacted action, who decided, the expiry and the grant
// scope. The coordinator stamps the same id on the tool outcome, so the
// receipt folds back into who asked, who approved and what ran
// (auditlog.ListReceipts). Denied, expired and cancelled requests get
// receipts too; a standing allow-always grant that short-circuits the
// prompt is recorded as a decision by that grant, never as silence.
// Decision is the permission vocabulary, stated once. Surfaces used to
// re-declare the three words each (one copy explicitly "stated here
// rather than imported"), so a typo on one surface parked a request
// that could only time out.
type Decision string

const (
	DecisionAllowOnce   Decision = "allowOnce"
	DecisionAllowAlways Decision = "allowAlways"
	DecisionDeny        Decision = "deny"
)

// ParseDecision validates a decision word from a surface boundary.
func ParseDecision(raw string) (Decision, bool) {
	switch Decision(raw) {
	case DecisionAllowOnce, DecisionAllowAlways, DecisionDeny:
		return Decision(raw), true
	}
	return "", false
}

// Allowed reports whether the decision lets the call run.
func (d Decision) Allowed() bool {
	return d == DecisionAllowOnce || d == DecisionAllowAlways
}

type Manager struct {
	waiter.Manager
	alwaysMu sync.Mutex
	always   map[string]bool

	pendingMu sync.Mutex
	pending   map[string]*pendingReceipt
}

type pendingReceipt struct {
	request  Request
	id       string
	decider  auditlog.Actor
	answered bool
}

// Request is one sensitive action asking for approval. Scope is the
// actor+chat allow-always scope (u<user>:c<chat>); AuditScope is the
// audit isolation scope (owner, telegram-group:<id>). Args are only ever
// stored as the audit log's redacted preview plus hash.
type Request struct {
	SessionID  string
	RequestID  string
	Tool       string
	PermKey    string
	Scope      string
	AuditScope string
	ChatID     string
	Requester  auditlog.Actor
	Args       map[string]any
	// Forced parks even when a standing grant exists and never records
	// allow-always: a restricted member's bash, connector and mcp calls.
	Forced  bool
	Timeout time.Duration
}

func NewManager() *Manager {
	return &Manager{
		Manager: *waiter.New(),
		always:  make(map[string]bool),
		pending: make(map[string]*pendingReceipt),
	}
}

var Default = NewManager()

// defaultTimeout is how long a permission request waits before it fails.
const defaultTimeout = 5 * time.Minute

func alwaysKey(scope, toolName string) string { return scope + "\x00" + toolName }

// receiptIndex links a parked or finished call to its receipt id for the
// coordinator's outcome events. It is package-level because surfaces own
// different managers (the terminal has its own) while the coordinator
// only knows the session and call id. Bounded: linkage only matters
// until the tool outcome lands, minutes later at most.
var receiptIndex = struct {
	sync.Mutex
	byCall map[string]string
	order  []string
}{byCall: make(map[string]string)}

const receiptIndexCap = 2048

func registerReceipt(sessionID, requestID, receiptID string) {
	receiptIndex.Lock()
	defer receiptIndex.Unlock()
	// Exact session+call, plus a call-only fallback: a subagent child
	// runs under its own session id while its permission prompt parks
	// under the parent's, and the child's outcome event still has to
	// find the receipt. Provider call ids are unique in practice; the
	// exact key wins whenever both exist.
	for _, key := range []string{waiter.Key(sessionID, requestID), "\x00" + requestID} {
		if _, exists := receiptIndex.byCall[key]; !exists {
			receiptIndex.order = append(receiptIndex.order, key)
		}
		receiptIndex.byCall[key] = receiptID
	}
	for len(receiptIndex.order) > receiptIndexCap {
		delete(receiptIndex.byCall, receiptIndex.order[0])
		receiptIndex.order = receiptIndex.order[1:]
	}
}

// ReceiptFor returns the receipt id minted for one call, or "" when the
// call never went through a permission manager.
func ReceiptFor(sessionID, requestID string) string {
	receiptIndex.Lock()
	defer receiptIndex.Unlock()
	if id := receiptIndex.byCall[waiter.Key(sessionID, requestID)]; id != "" {
		return id
	}
	return receiptIndex.byCall["\x00"+requestID]
}

func mintReceiptID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic("ceraa: crypto/rand unavailable: " + err.Error())
	}
	return "apr_" + hex.EncodeToString(buf)
}

// normalize fills the attribution a bare legacy call did not carry, from
// the actor+chat scope when there is one. An unresolved requester stays
// "unknown" rather than inheriting the owner: a receipt must not credit
// the owner with a member's request.
func (r *Request) normalize() {
	if r.PermKey == "" {
		r.PermKey = r.Tool
	}
	if r.Tool == "" {
		r.Tool = r.PermKey
	}
	if user, chat, ok := strings.Cut(r.Scope, ":c"); ok && strings.HasPrefix(user, "u") {
		if r.Requester.ID == "" {
			r.Requester.ID = strings.TrimPrefix(user, "u")
		}
		if r.ChatID == "" {
			r.ChatID = chat
		}
		if r.Requester.Source == "" {
			r.Requester.Source = "telegram"
		}
	}
	if r.Requester.ID == "" {
		r.Requester.ID = "unknown"
	}
	if r.Requester.Role == "" {
		// Surfaces stamp the real role (a group member is "member");
		// the legacy unscoped callers are the local owner.
		r.Requester.Role = "owner"
	}
	if r.Requester.Source == "" {
		r.Requester.Source = "local"
	}
	if r.AuditScope == "" {
		if strings.HasPrefix(r.ChatID, "-") {
			r.AuditScope = "telegram-group:" + r.ChatID
		} else {
			r.AuditScope = "owner"
		}
	}
	if r.Timeout <= 0 {
		r.Timeout = defaultTimeout
	}
}

func (r Request) grantScope(kind string) string {
	if kind == "none" {
		return "none"
	}
	return fmt.Sprintf("%s:actor=%s chat=%s tool=%s", kind, r.Requester.ID, r.ChatID, r.PermKey)
}

func (r Request) baseEvent(receiptID string) auditlog.Event {
	preview, argsHash := auditlog.SummarizeArgs(r.Args)
	return auditlog.Event{
		Actor:     r.Requester,
		Scope:     r.AuditScope,
		ChatID:    r.ChatID,
		SessionID: r.SessionID,
		Tool:      r.Tool,
		Summary:   preview,
		Detail: map[string]string{
			"receipt_id": receiptID,
			"short_code": auditlog.ShortCodeFor(receiptID),
			"call_id":    r.RequestID,
			"perm_key":   r.PermKey,
			"args_hash":  argsHash,
			"forced":     strconv.FormatBool(r.Forced),
		},
	}
}

// CreateReceipt parks the request, records its receipt, and waits for a
// decision. ready runs once the waiter is registered and receives the
// receipt id, so the prompt a human answers can name the receipt it
// will settle. The returned decision keeps the legacy vocabulary
// (allowOnce, allowAlways, deny); a timeout or cancellation returns the
// wait error with an expired or cancelled receipt already recorded.
func (m *Manager) CreateReceipt(parent context.Context, req Request, ready func(receiptID string)) (Decision, string, error) {
	req.normalize()
	receiptID := mintReceiptID()
	registerReceipt(req.SessionID, req.RequestID, receiptID)
	expiresAt := time.Now().UTC().Add(req.Timeout)

	requested := req.baseEvent(receiptID)
	requested.Type = "approval.requested"
	requested.Outcome = "pending"
	requested.Detail["grant_scope"] = req.grantScope("once-or-always")
	requested.Detail["expires_at"] = expiresAt.Format(time.RFC3339)
	auditlog.RecordBestEffort(requested)

	if !req.Forced && m.IsAlwaysAllowed(req.Scope, req.PermKey) {
		// No prompt is shown, but the decision still gets its receipt:
		// a standing grant approving silently is exactly what an admin
		// later needs to be able to see.
		m.recordDecision(req, receiptID, DecisionAllowAlways, expiresAt,
			auditlog.Actor{ID: "standing-grant", Role: "owner", Source: "permission"}, nil)
		return DecisionAllowAlways, receiptID, nil
	}

	pending := &pendingReceipt{request: req, id: receiptID}
	key := waiter.Key(req.SessionID, req.RequestID)
	m.pendingMu.Lock()
	m.pending[key] = pending
	m.pendingMu.Unlock()

	rawDecision, err := m.Manager.Wait(parent, req.SessionID, req.RequestID, req.Timeout, defaultTimeout, "permission", func() {
		if ready != nil {
			ready(receiptID)
		}
	})

	m.pendingMu.Lock()
	decider := pending.decider
	delete(m.pending, key)
	m.pendingMu.Unlock()
	if decider.ID == "" {
		decider = auditlog.Actor{ID: "unknown", Role: "owner", Source: req.Requester.Source}
	}
	decision, _ := ParseDecision(rawDecision)
	m.recordDecision(req, receiptID, decision, expiresAt, decider, err)
	return decision, receiptID, err
}

// recordDecision appends the approval.decided half of a receipt.
func (m *Manager) recordDecision(req Request, receiptID string, decision Decision, expiresAt time.Time, decider auditlog.Actor, waitErr error) {
	ev := req.baseEvent(receiptID)
	ev.Type = "approval.decided"
	ev.Detail["decision"] = string(decision)
	ev.Detail["expires_at"] = expiresAt.Format(time.RFC3339)
	ev.Detail["requester_id"] = req.Requester.ID
	ev.Detail["requester_role"] = req.Requester.Role
	ev.Detail["decider_id"] = decider.ID
	ev.Detail["decider_role"] = decider.Role
	ev.Detail["decider_source"] = decider.Source
	switch {
	case waitErr != nil && errors.Is(waitErr, waiter.ErrTimeout):
		ev.Outcome = "expired"
		ev.Detail["grant_scope"] = req.grantScope("none")
		ev.Detail["decider_id"] = "none"
		ev.Detail["decider_role"] = ""
		ev.Detail["decider_source"] = ""
		ev.Detail["error"] = auditlog.Preview(waitErr.Error(), 200)
	case waitErr != nil:
		ev.Outcome = "cancelled"
		ev.Detail["grant_scope"] = req.grantScope("none")
		ev.Detail["error"] = auditlog.Preview(waitErr.Error(), 200)
	case decision == DecisionAllowOnce:
		ev.Outcome = "approved_once"
		ev.Detail["grant_scope"] = req.grantScope("once")
	case decision == DecisionAllowAlways && req.Forced:
		// The tap said always, but a forced call records no standing
		// grant; the receipt grants this call only and says so.
		ev.Outcome = "approved_always"
		ev.Detail["grant_scope"] = req.grantScope("once")
	case decision == DecisionAllowAlways:
		ev.Outcome = "approved_always"
		ev.Detail["grant_scope"] = req.grantScope("always")
	default:
		ev.Outcome = "denied"
		ev.Detail["grant_scope"] = req.grantScope("none")
	}
	auditlog.RecordBestEffort(ev)
}

// AnswerBy delivers a decision and names who made it on the receipt.
// It reports false when no waiter is parked under the session and
// request, or when the waiter already resolved.
func (m *Manager) AnswerBy(sessionID, requestID string, decision Decision, decider auditlog.Actor) bool {
	key := waiter.Key(sessionID, requestID)
	// The decider is stamped under the same lock CreateReceipt reads it
	// with after Wait returns, and held across the answer itself:
	// stamping after delivering would race the waiter waking and
	// recording an unattributed decision.
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	pending := m.pending[key]
	if pending != nil && pending.answered {
		return false
	}
	if pending != nil {
		pending.answered = true
		pending.decider = decider
	}
	if _, ok := ParseDecision(string(decision)); !ok || !m.Manager.Answer(sessionID, requestID, string(decision)) {
		if pending != nil {
			pending.answered = false
			pending.decider = auditlog.Actor{}
		}
		return false
	}
	return true
}

// Answer is AnswerBy with an unattributed decider, for surfaces that do
// not know who tapped. Prefer AnswerBy: a receipt that cannot name its
// approver is half a receipt.
func (m *Manager) Answer(sessionID, requestID string, decision Decision) bool {
	return m.AnswerBy(sessionID, requestID, decision, auditlog.Actor{})
}

// Create parks the request and waits for a decision, honoring allow-always
// in the unscoped (local owner) scope.
func (m *Manager) Create(parent context.Context, sessionID, requestID, toolName string, timeout time.Duration, ready func()) (Decision, error) {
	return m.CreateScoped(parent, sessionID, requestID, toolName, "", timeout, ready)
}

// CreateScoped is Create with an actor+chat scope: only a grant recorded
// for this exact scope short-circuits the prompt.
func (m *Manager) CreateScoped(parent context.Context, sessionID, requestID, toolName, scope string, timeout time.Duration, ready func()) (Decision, error) {
	decision, _, err := m.CreateReceipt(parent, Request{
		SessionID: sessionID, RequestID: requestID, PermKey: toolName,
		Scope: scope, Timeout: timeout,
	}, func(string) {
		if ready != nil {
			ready()
		}
	})
	return decision, err
}

// CreateForced parks the request even when a grant exists. Member bash
// uses it: every command is owner-approved, allow-always never applies.
func (m *Manager) CreateForced(parent context.Context, sessionID, requestID string, timeout time.Duration, ready func()) (Decision, error) {
	decision, _, err := m.CreateReceipt(parent, Request{
		SessionID: sessionID, RequestID: requestID, Forced: true, Timeout: timeout,
	}, func(string) {
		if ready != nil {
			ready()
		}
	})
	return decision, err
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
