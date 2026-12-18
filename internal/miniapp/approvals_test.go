package miniapp

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/internal/auditlog"
)

func seedApproval(t *testing.T, id, scope, requester string) {
	t.Helper()
	detail := map[string]string{
		"receipt_id": id, "call_id": "call-1", "perm_key": "bash", "args_hash": "abc",
		"grant_scope": "once:actor=" + requester,
		"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	if err := auditlog.Record(auditlog.Event{
		Type: "approval.requested", Outcome: "pending", Scope: scope, SessionID: "sess",
		Tool: "bash", Actor: auditlog.Actor{ID: requester, Role: "member", Source: "telegram"},
		Detail: detail,
	}); err != nil {
		t.Fatal(err)
	}
	detail["decision"] = "allowOnce"
	detail["decider_id"] = "42"
	detail["decider_role"] = "owner"
	detail["decider_source"] = "telegram"
	if err := auditlog.Record(auditlog.Event{
		Type: "approval.decided", Outcome: "approved_once", Scope: scope, SessionID: "sess",
		Tool: "bash", Actor: auditlog.Actor{ID: requester, Role: "member", Source: "telegram"},
		Detail: detail,
	}); err != nil {
		t.Fatal(err)
	}
}

// The approvals API is owner-only and scope-safe, like the audit API it
// folds from.
func TestApprovalsAPIIsOwnerOnlyAndScopeSafe(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	seedApproval(t, "apr_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "owner", "42")
	seedApproval(t, "apr_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "telegram-group:-100", "777")
	server, _, _ := newFixture(t, testUser)

	if rec := do(t, server.Handler(), http.MethodGet, "/api/approvals", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated approvals = %d, want 401", rec.Code)
	}
	stranger := initDataFor(t, testToken, testUser+1, 0)
	if rec := do(t, server.Handler(), http.MethodGet, "/api/approvals", stranger); rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner approvals = %d, want 403", rec.Code)
	}
	if rec := do(t, server.Handler(), http.MethodGet, "/api/approvals/export", stranger); rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner approvals export = %d, want 403", rec.Code)
	}

	owner := initDataFor(t, testToken, testUser, 0)
	rec := do(t, server.Handler(), http.MethodGet, "/api/approvals?scope=telegram-group:-100", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner approvals = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Receipts []auditlog.Receipt `json:"receipts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Receipts) != 1 || body.Receipts[0].Requester.ID != "777" ||
		body.Receipts[0].Status != "approved_once" {
		t.Fatalf("scoped receipts = %+v", body.Receipts)
	}

	rec = do(t, server.Handler(), http.MethodGet, "/api/approvals/apr_bbbbbbbb?scope=telegram-group:-100", owner)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "apr_bbbb") {
		t.Fatalf("show = %d: %s", rec.Code, rec.Body.String())
	}
	rec = do(t, server.Handler(), http.MethodGet, "/api/approvals/apr_bbbbbbbb?scope=owner", owner)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-scope show = %d, want 404", rec.Code)
	}

	rec = do(t, server.Handler(), http.MethodGet, "/api/approvals/export?format=csv&scope=owner", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "apr_bbbb") || !strings.Contains(rec.Body.String(), "apr_aaaa") {
		t.Fatalf("owner export crossed scope:\n%s", rec.Body.String())
	}
}
