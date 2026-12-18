package secret

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/auditlog"
)

func TestSecretChangesAuditMetadataNeverValues(t *testing.T) {
	dir := t.TempDir()
	auditPath := filepath.Join(dir, "audit.jsonl")
	t.Setenv("CERAA_AUDIT_FILE", auditPath)
	if err := Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
	if err := SetUser("openai", "hunter2-secret-value"); err != nil {
		t.Fatal(err)
	}
	if err := RenameUser("openai", "openai-main"); err != nil {
		t.Fatal(err)
	}
	if err := Delete("openai-main"); err != nil {
		t.Fatal(err)
	}
	events, err := auditlog.Read(auditlog.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[0].Type != "secret.set" ||
		events[1].Type != "secret.renamed" || events[2].Type != "secret.deleted" {
		t.Fatalf("secret events = %+v", events)
	}
	if events[0].Detail["secret_name"] != "openai" || events[0].Detail["secret_length"] == "" {
		t.Fatalf("secret metadata missing: %+v", events[0])
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "hunter2-secret-value") {
		t.Fatalf("audit log leaked a secret value:\n%s", raw)
	}
}
