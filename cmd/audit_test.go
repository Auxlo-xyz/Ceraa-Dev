package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/auditlog"
)

func TestAuditCLIListExportVerifyAndAgentGuard(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	if err := auditlog.Record(auditlog.Event{Type: "tool.completed", Tool: "bash",
		Actor: auditlog.Actor{ID: "42", Role: "owner", Source: "telegram"}, Outcome: "completed"}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	auditListCmd.SetOut(&out)
	auditListFlags.limit = 50
	if err := runAuditList(auditListCmd); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "tool.completed") || !strings.Contains(out.String(), "tool=bash") {
		t.Fatalf("audit list:\n%s", out.String())
	}

	out.Reset()
	auditVerifyCmd.SetOut(&out)
	if err := auditVerifyCmd.RunE(auditVerifyCmd, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "audit chain ok: 1 events") {
		t.Fatalf("audit verify:\n%s", out.String())
	}

	// An agent shell must not read the record of its own actions.
	t.Setenv("CERAA_SESSION_ID", "sess-agent")
	if err := guardAgentCLI(guardCmd("audit", "export"), nil); err == nil {
		t.Fatal("agent shell was allowed to export the audit log")
	}
}
