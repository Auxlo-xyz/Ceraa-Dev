package auditlog

// receipts.go derives approval receipts from the audit chain. A receipt
// is not a second store: the permission manager appends
// approval.requested and approval.decided events carrying a receipt id,
// the coordinator stamps the same id on its permission.decision and
// tool.* outcome events, and this file folds those records back into
// one durable answer to "who asked, who decided, what ran". Because the
// source is the hash-chained log, a receipt cannot be edited without
// breaking verification, and scope filtering here is exact for the same
// reason Filter.Scope is: a group export must never carry owner
// receipts.

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Receipt is one sensitive-action approval, folded from its audit
// events. Status is pending, approved_once, approved_always, denied,
// expired, cancelled or error. ToolOutcome is the linked tool result
// (completed, failed, canceled, unknown), not_run when the decision
// blocked the call, or empty while an approved call has not finished.
type Receipt struct {
	ID              string    `json:"id"`
	ShortCode       string    `json:"short_code"`
	Status          string    `json:"status"`
	RequestedAt     time.Time `json:"requested_at"`
	ExpiresAt       time.Time `json:"expires_at,omitempty"`
	DecidedAt       time.Time `json:"decided_at,omitempty"`
	Requester       Actor     `json:"requester"`
	Decider         Actor     `json:"decider,omitempty"`
	Scope           string    `json:"scope,omitempty"`
	ChatID          string    `json:"chat_id,omitempty"`
	SessionID       string    `json:"session_id,omitempty"`
	RunID           string    `json:"run_id,omitempty"`
	CallID          string    `json:"call_id,omitempty"`
	Tool            string    `json:"tool,omitempty"`
	PermKey         string    `json:"perm_key,omitempty"`
	ArgsPreview     string    `json:"args_preview,omitempty"`
	ArgsHash        string    `json:"args_hash,omitempty"`
	Decision        string    `json:"decision,omitempty"`
	GrantScope      string    `json:"grant_scope,omitempty"`
	Forced          bool      `json:"forced,omitempty"`
	ToolOutcome     string    `json:"tool_outcome,omitempty"`
	ToolCompletedAt time.Time `json:"tool_completed_at,omitempty"`
	DurationMS      int64     `json:"duration_ms,omitempty"`
	Error           string    `json:"error,omitempty"`
	AuditSeqs       []int64   `json:"audit_seqs,omitempty"`
	ChainHead       string    `json:"chain_head,omitempty"`
}

// ReceiptFilter narrows a receipt list or export. Scope and ActorID
// match exactly (ActorID is the requester); Status matches the derived
// status. Limit keeps the most recent matches in chronological order.
type ReceiptFilter struct {
	Scope     string
	ActorID   string
	Status    string
	SessionID string
	Limit     int
}

func (f ReceiptFilter) matches(r Receipt) bool {
	if f.Scope != "" && r.Scope != f.Scope {
		return false
	}
	if f.ActorID != "" && r.Requester.ID != f.ActorID {
		return false
	}
	if f.Status != "" && r.Status != f.Status {
		return false
	}
	if f.SessionID != "" && r.SessionID != f.SessionID {
		return false
	}
	return true
}

// ShortCodeFor is the human-copyable form of a receipt id shown in
// prompts: the id's first eight hex characters behind the apr_ prefix.
func ShortCodeFor(id string) string {
	trimmed := strings.TrimPrefix(id, "apr_")
	if len(trimmed) > 8 {
		trimmed = trimmed[:8]
	}
	return "apr_" + trimmed
}

// ListReceipts folds every retained approval event into receipts,
// oldest first.
func ListReceipts(filter ReceiptFilter) ([]Receipt, error) {
	byID := map[string]*Receipt{}
	var order []string
	err := scan(func(e Event) error {
		id := e.Detail["receipt_id"]
		if id == "" {
			return nil
		}
		if e.Type != "approval.requested" && e.Type != "approval.decided" &&
			e.Type != "permission.decision" && !strings.HasPrefix(e.Type, "tool.") {
			return nil
		}
		r, ok := byID[id]
		if !ok {
			r = &Receipt{ID: id, ShortCode: ShortCodeFor(id), Status: "pending", RequestedAt: e.Time}
			byID[id] = r
			order = append(order, id)
		}
		r.AuditSeqs = append(r.AuditSeqs, e.Seq)
		r.ChainHead = e.Hash
		if r.Scope == "" {
			r.Scope = e.Scope
		}
		if r.ChatID == "" {
			r.ChatID = e.ChatID
		}
		if r.SessionID == "" {
			r.SessionID = e.SessionID
		}
		if r.RunID == "" {
			r.RunID = e.RunID
		}
		if r.Tool == "" {
			r.Tool = e.Tool
		}
		if v := e.Detail["call_id"]; v != "" && r.CallID == "" {
			r.CallID = v
		}
		if v := e.Detail["perm_key"]; v != "" && r.PermKey == "" {
			r.PermKey = v
		}
		if v := e.Detail["args_hash"]; v != "" && r.ArgsHash == "" {
			r.ArgsHash = v
		}
		if e.Detail["forced"] == "true" {
			r.Forced = true
		}
		switch e.Type {
		case "approval.requested":
			r.RequestedAt = e.Time
			r.Requester = e.Actor
			r.ArgsPreview = e.Summary
			r.GrantScope = e.Detail["grant_scope"]
			if v := e.Detail["expires_at"]; v != "" {
				r.ExpiresAt, _ = time.Parse(time.RFC3339, v)
			}
		case "approval.decided":
			r.Status = e.Outcome
			r.Decision = e.Detail["decision"]
			r.DecidedAt = e.Time
			if r.Requester.ID == "" {
				r.Requester = Actor{ID: e.Detail["requester_id"], Role: e.Detail["requester_role"], Source: e.Actor.Source}
			}
			r.Decider = Actor{
				ID:     e.Detail["decider_id"],
				Role:   e.Detail["decider_role"],
				Source: e.Detail["decider_source"],
			}
			if v := e.Detail["grant_scope"]; v != "" {
				r.GrantScope = v
			}
			if v := e.Detail["expires_at"]; v != "" && r.ExpiresAt.IsZero() {
				r.ExpiresAt, _ = time.Parse(time.RFC3339, v)
			}
			if r.ArgsPreview == "" {
				r.ArgsPreview = e.Summary
			}
			r.Error = e.Detail["error"]
		default:
			// permission.decision and tool.* carry the outcome linkage.
			if strings.HasPrefix(e.Type, "tool.") {
				r.ToolOutcome = e.Outcome
				r.ToolCompletedAt = e.Time
				r.DurationMS = e.DurationMS
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]Receipt, 0, len(order))
	for _, id := range order {
		r := *byID[id]
		if r.Status == "pending" && !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
			// The prompt window closed with no decision record: the
			// process died mid-wait, or the timeout record was lost.
			// Either way the approval is expired, not still open.
			r.Status = "expired"
		}
		switch r.Status {
		case "denied", "expired", "cancelled", "error":
			// The coordinator records a failed tool event for a blocked
			// call; the receipt says plainly that nothing ran.
			if r.ToolOutcome != "" {
				r.ToolOutcome = "not_run"
			}
		}
		if filter.matches(r) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].RequestedAt.Before(out[j].RequestedAt) })
	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[len(out)-filter.Limit:]
	}
	return out, nil
}

// GetReceipt resolves a full id, a short code, or a unique id prefix.
// A non-empty scope must match exactly, so a receipt from another scope
// reads as not found rather than leaking its existence.
func GetReceipt(query, scope string) (Receipt, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return Receipt{}, fmt.Errorf("receipt id is required")
	}
	receipts, err := ListReceipts(ReceiptFilter{Scope: scope})
	if err != nil {
		return Receipt{}, err
	}
	var matches []Receipt
	for _, r := range receipts {
		if r.ID == query || r.ShortCode == query ||
			(len(query) >= 6 && strings.HasPrefix(r.ID, query)) {
			matches = append(matches, r)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return Receipt{}, fmt.Errorf("no approval receipt %q", query)
	default:
		return Receipt{}, fmt.Errorf("receipt %q is ambiguous (%d matches); use the full id", query, len(matches))
	}
}

// ExportReceipts writes matching receipts as JSON lines or CSV.
func ExportReceipts(w io.Writer, filter ReceiptFilter, format string) (int, error) {
	receipts, err := ListReceipts(filter)
	if err != nil {
		return 0, err
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "jsonl", "json":
		enc := json.NewEncoder(w)
		for _, r := range receipts {
			if err := enc.Encode(r); err != nil {
				return 0, err
			}
		}
	case "csv":
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"id", "short_code", "status", "requested_at", "expires_at",
			"decided_at", "requester_id", "requester_role", "decider_id", "decider_role",
			"scope", "chat_id", "session_id", "run_id", "call_id", "tool", "perm_key",
			"args_preview", "args_hash", "decision", "grant_scope", "tool_outcome",
			"tool_completed_at", "duration_ms", "error", "chain_head"})
		for _, r := range receipts {
			_ = cw.Write([]string{
				r.ID, r.ShortCode, r.Status, formatReceiptTime(r.RequestedAt),
				formatReceiptTime(r.ExpiresAt), formatReceiptTime(r.DecidedAt),
				r.Requester.ID, r.Requester.Role, r.Decider.ID, r.Decider.Role,
				r.Scope, r.ChatID, r.SessionID, r.RunID, r.CallID, r.Tool, r.PermKey,
				r.ArgsPreview, r.ArgsHash, r.Decision, r.GrantScope, r.ToolOutcome,
				formatReceiptTime(r.ToolCompletedAt), strconv.FormatInt(r.DurationMS, 10),
				r.Error, r.ChainHead,
			})
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			return 0, err
		}
	default:
		return 0, fmt.Errorf("unknown receipt export format %q (want jsonl or csv)", format)
	}
	return len(receipts), nil
}

func formatReceiptTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
