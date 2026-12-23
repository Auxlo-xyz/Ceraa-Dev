package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/internal/auditlog"
)

func seedCLIReceipt(t *testing.T) string {
	t.Helper()
	id := "apr_0123456789abcdef0123456789abcdef"
	detail := map[string]string{
		"receipt_id": id, "call_id": "call-1", "perm_key": "bash", "args_hash": "abc123",
		"grant_scope": "once:actor=777 chat=-100 tool=bash",
		"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	if err := auditlog.Record(auditlog.Event{
		Type: "approval.requested", Outcome: "pending", Scope: "telegram-group:-100",
		ChatID: "-100", SessionID: "sess", Tool: "bash", Summary: `{"command":"ls"}`,
		Actor: auditlog.Actor{ID: "777", Role: "member", Source: "telegram"}, Detail: detail,
	}); err != nil {
		t.Fatal(err)
	}
	detail["decision"] = "deny"
	detail["grant_scope"] = "none"
	detail["decider_id"] = "42"
	detail["decider_role"] = "owner"
	detail["decider_source"] = "telegram"
	if err := auditlog.Record(auditlog.Event{
		Type: "approval.decided", Outcome: "denied", Scope: "telegram-group:-100",
		ChatID: "-100", SessionID: "sess", Tool: "bash",
		Actor: auditlog.Actor{ID: "777", Role: "member", Source: "telegram"}, Detail: detail,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApprovalsCLIListShowExportAndAgentGuard(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	id := seedCLIReceipt(t)

	var out bytes.Buffer
	approvalsListCmd.SetOut(&out)
	approvalsListFlags = receiptFilterFlags{limit: 50}
	approvalsListOutput = outputFlags{}
	if err := runApprovalsList(approvalsListCmd); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "apr_01234567") || !strings.Contains(out.String(), "denied") ||
		!strings.Contains(out.String(), "asked by member") || !strings.Contains(out.String(), "decided by 42") {
		t.Fatalf("approvals list:\n%s", out.String())
	}

	out.Reset()
	approvalsShowCmd.SetOut(&out)
	approvalsShowScope = "telegram-group:-100"
	approvalsShowOutput = outputFlags{}
	if err := approvalsShowCmd.RunE(approvalsShowCmd, []string{"apr_01234567"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{id, "outcome: denied", "member/777", "owner/42", "approved: nothing, it was not approved", "fingerprint of those details: abc123"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("approvals show missing %q:\n%s", want, out.String())
		}
	}
	// Scope isolation on show: the group receipt is not an owner receipt.
	approvalsShowScope = "owner"
	if err := approvalsShowCmd.RunE(approvalsShowCmd, []string{"apr_01234567"}); err == nil {
		t.Fatal("cross-scope show succeeded")
	}
	approvalsShowScope = ""

	out.Reset()
	approvalsExportCmd.SetOut(&out)
	approvalsExportFlags = receiptFilterFlags{scope: "owner"}
	approvalsExportFormat = "csv"
	approvalsExportOut = ""
	if err := approvalsExportCmd.RunE(approvalsExportCmd, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "apr_0123") {
		t.Fatalf("owner export carried the group receipt:\n%s", out.String())
	}

	t.Setenv("CERAA_SESSION_ID", "sess-agent")
	if err := guardAgentCLI(guardCmd("approvals", "list"), nil); err == nil {
		t.Fatal("agent shell was allowed to list approval receipts")
	}
}
