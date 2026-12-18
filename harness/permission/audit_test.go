package permission

import (
	"path/filepath"
	"testing"

	"ceraa/internal/auditlog"
)

func TestGrantChangesAreAuditedOnce(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	manager := NewManager()
	manager.SeedAlwaysScoped("u7:c-100", "read")
	manager.AllowAlwaysScoped("u7:c-100", "bash")
	manager.AllowAlwaysScoped("u7:c-100", "bash")
	manager.ClearAlwaysScoped("u7:c-100", "bash")
	manager.ClearAlwaysScoped("u7:c-100", "bash")

	events, err := auditlog.Read(auditlog.Filter{Type: "permission.grant_changed"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Outcome != "granted" || events[1].Outcome != "revoked" {
		t.Fatalf("grant events = %+v", events)
	}
	if events[0].Actor.ID != "7" || events[0].ChatID != "-100" || events[0].Scope != "telegram-group:-100" {
		t.Fatalf("grant attribution = %+v", events[0])
	}
}
