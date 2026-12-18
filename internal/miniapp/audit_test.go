package miniapp

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/auditlog"
)

// The audit export is owner-only and scope-safe: no credential and a
// non-owner credential are both refused, and a group-scoped export never
// carries owner events.
func TestAuditAPIIsOwnerOnlyAndScopeSafe(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	if err := auditlog.Record(auditlog.Event{Type: "run.started", Scope: "owner",
		Actor: auditlog.Actor{ID: "1", Role: "owner"}}); err != nil {
		t.Fatal(err)
	}
	if err := auditlog.Record(auditlog.Event{Type: "run.started", Scope: "telegram-group:-100",
		Actor: auditlog.Actor{ID: "2", Role: "member"}}); err != nil {
		t.Fatal(err)
	}
	server, _, _ := newFixture(t, testUser)

	if rec := do(t, server.Handler(), http.MethodGet, "/api/audit", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated audit list = %d, want 401", rec.Code)
	}
	stranger := initDataFor(t, testToken, testUser+1, 0)
	if rec := do(t, server.Handler(), http.MethodGet, "/api/audit/export", stranger); rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner audit export = %d, want 403", rec.Code)
	}

	owner := initDataFor(t, testToken, testUser, 0)
	rec := do(t, server.Handler(), http.MethodGet, "/api/audit?scope=telegram-group:-100", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner audit list = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Events    []auditlog.Event `json:"events"`
		ChainOK   bool             `json:"chain_ok"`
		ChainHead string           `json:"chain_head"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Events) != 1 || body.Events[0].Scope != "telegram-group:-100" || !body.ChainOK || body.ChainHead == "" {
		t.Fatalf("scoped audit list = %+v", body)
	}

	rec = do(t, server.Handler(), http.MethodGet, "/api/audit/export?format=csv&scope=owner", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner audit export = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "telegram-group") {
		t.Fatalf("owner export carried a group event:\n%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "audit.exported") {
		t.Fatalf("export did not record itself:\n%s", rec.Body.String())
	}
}
