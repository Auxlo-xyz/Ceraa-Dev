package telegram

import (
	"strings"
	"testing"
)

// The prompt an owner answers names its receipt and the member who
// requested it; the decision message is the plain outcome with the
// tick or cross glyph, no receipt code or internal decision name.
func TestPermissionPromptAndDecisionNameReceiptAndRequester(t *testing.T) {
	receiptID := "apr_0123456789abcdef0123456789abcdef"
	member := runActor{userID: 777, restricted: true}
	text := permissionPromptText("From group Ops:\n", "bash",
		map[string]any{"command": "ls -la"}, receiptID, approvalRequesterLabel(member))
	for _, want := range []string{"From group Ops:", "Permission required for `bash`",
		"Receipt `apr_01234567`", "requested by member 777"} {
		if !strings.Contains(text, want) {
			t.Fatalf("prompt missing %q:\n%s", want, text)
		}
	}
	for decision, want := range map[string]string{
		"allowOnce":                   "✓ Permission granted.",
		"allowAlways":                 "✓ Permission granted.",
		"deny":                        "✕ Granting permission failed.",
		"expired or already answered": "✕ Granting permission failed.",
	} {
		if got := permissionDecisionText(decision); got != want {
			t.Fatalf("decision text for %q = %q, want %q", decision, got, want)
		}
	}
	if got := approvalAuditScope(-100123); got != "telegram-group:-100123" {
		t.Fatalf("group audit scope = %q", got)
	}
	if got := approvalAuditScope(42); got != "owner" {
		t.Fatalf("owner audit scope = %q", got)
	}
}
