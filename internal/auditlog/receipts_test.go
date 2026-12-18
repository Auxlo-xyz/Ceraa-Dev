package auditlog

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func seedReceipt(t *testing.T, id, scope, requesterID, role, status string, expires time.Time) {
	t.Helper()
	detail := map[string]string{
		"receipt_id": id, "short_code": ShortCodeFor(id), "call_id": "call-" + id,
		"perm_key": "bash", "args_hash": "abc123", "grant_scope": "once:actor=" + requesterID,
		"expires_at": expires.UTC().Format(time.RFC3339),
	}
	if err := Record(Event{
		Type: "approval.requested", Outcome: "pending", Scope: scope, SessionID: "sess",
		Tool: "bash", Summary: `{"command":"ls"}`,
		Actor: Actor{ID: requesterID, Role: role, Source: "telegram"}, Detail: detail,
	}); err != nil {
		t.Fatal(err)
	}
	if status == "pending" {
		return
	}
	decided := map[string]string{}
	for k, v := range detail {
		decided[k] = v
	}
	decided["decision"] = "allowOnce"
	decided["requester_id"] = requesterID
	decided["requester_role"] = role
	decided["decider_id"] = "42"
	decided["decider_role"] = "owner"
	decided["decider_source"] = "telegram"
	if err := Record(Event{
		Type: "approval.decided", Outcome: status, Scope: scope, SessionID: "sess",
		RunID: "run-1", Tool: "bash",
		Actor: Actor{ID: requesterID, Role: role, Source: "telegram"}, Detail: decided,
	}); err != nil {
		t.Fatal(err)
	}
}

// Receipts fold from the chain, link their tool outcome, and never
// cross scope: a group list, show or export cannot carry owner
// receipts, and the reverse holds too.
func TestReceiptsScopeIsolationAndOutcomeLinkage(t *testing.T) {
	useTempLog(t)
	future := time.Now().Add(time.Hour)
	seedReceipt(t, "apr_11111111111111111111111111111111", "owner", "42", "owner", "approved_once", future)
	seedReceipt(t, "apr_22222222222222222222222222222222", "telegram-group:-100", "777", "member", "approved_once", future)
	// The group call's tool outcome links back by receipt id.
	if err := Record(Event{
		Type: "tool.completed", Outcome: "completed", Scope: "telegram-group:-100",
		SessionID: "sess", RunID: "run-1", Tool: "bash", DurationMS: 25,
		Actor:  Actor{ID: "777", Role: "member", Source: "telegram"},
		Detail: map[string]string{"receipt_id": "apr_22222222222222222222222222222222", "call_id": "call-apr_2222"},
	}); err != nil {
		t.Fatal(err)
	}
	// A pending receipt past its expiry reads expired, not open.
	seedReceipt(t, "apr_33333333333333333333333333333333", "owner", "42", "owner", "pending", time.Now().Add(-time.Minute))

	group, err := ListReceipts(ReceiptFilter{Scope: "telegram-group:-100"})
	if err != nil {
		t.Fatal(err)
	}
	if len(group) != 1 || group[0].Requester.ID != "777" || group[0].Decider.ID != "42" ||
		group[0].ToolOutcome != "completed" || group[0].DurationMS != 25 || group[0].RunID != "run-1" {
		t.Fatalf("group receipts = %+v", group)
	}
	owner, err := ListReceipts(ReceiptFilter{Scope: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if len(owner) != 2 {
		t.Fatalf("owner receipts = %+v", owner)
	}
	expired, err := ListReceipts(ReceiptFilter{Status: "expired"})
	if err != nil || len(expired) != 1 || !strings.HasPrefix(expired[0].ID, "apr_3333") {
		t.Fatalf("expired = %+v, %v", expired, err)
	}

	// Show by short code works in scope and reads as not found out of it.
	if _, err := GetReceipt("apr_22222222", "telegram-group:-100"); err != nil {
		t.Fatal(err)
	}
	if _, err := GetReceipt("apr_22222222", "owner"); err == nil {
		t.Fatal("group receipt visible under owner scope")
	}
	if _, err := GetReceipt("apr_11111111", "telegram-group:-100"); err == nil {
		t.Fatal("owner receipt visible under group scope")
	}

	var buf bytes.Buffer
	n, err := ExportReceipts(&buf, ReceiptFilter{Scope: "telegram-group:-100"}, "csv")
	if err != nil || n != 1 {
		t.Fatalf("export n=%d err=%v", n, err)
	}
	if strings.Contains(buf.String(), "apr_1111") || !strings.Contains(buf.String(), "apr_2222") {
		t.Fatalf("scoped export crossed scope:\n%s", buf.String())
	}
	buf.Reset()
	n, err = ExportReceipts(&buf, ReceiptFilter{ActorID: "777"}, "jsonl")
	if err != nil || n != 1 || strings.Contains(buf.String(), "apr_1111") {
		t.Fatalf("actor export n=%d err=%v:\n%s", n, err, buf.String())
	}
	if _, _, err := Verify(); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}
