package permission

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/internal/auditlog"
)

func memberRequest(callID string) Request {
	return Request{
		SessionID: "sess-group", RequestID: callID, Tool: "bash", PermKey: "bash",
		Scope: "u777:c-100123", AuditScope: "telegram-group:-100123", ChatID: "-100123",
		Requester: auditlog.Actor{ID: "777", Role: "member", Source: "telegram"},
		Args:      map[string]any{"command": "echo api_key=sk-secretvalue123"},
		Forced:    true, Timeout: time.Second,
	}
}

// A member's forced call parks, the prompt learns its receipt id, the
// owner's tap is named as decider, and the folded receipt carries the
// requester, redacted args, expiry and a once-only grant scope even
// though the tap said allowAlways.
func TestReceiptApproveLifecycle(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CERAA_AUDIT_FILE", auditPath)
	manager := NewManager()
	ready := make(chan string, 1)
	result := make(chan string, 1)
	go func() {
		decision, receiptID, err := manager.CreateReceipt(context.Background(), memberRequest("call-1"), func(id string) {
			ready <- id
		})
		if err != nil {
			result <- "error: " + err.Error()
			return
		}
		result <- string(decision) + " " + receiptID
	}()
	receiptID := <-ready
	if !strings.HasPrefix(receiptID, "apr_") || len(receiptID) != 36 {
		t.Fatalf("receipt id = %q", receiptID)
	}
	if got := ReceiptFor("sess-group", "call-1"); got != receiptID {
		t.Fatalf("ReceiptFor = %q, want %q", got, receiptID)
	}
	owner := auditlog.Actor{ID: "42", Role: "owner", Source: "telegram"}
	if !manager.AnswerBy("sess-group", "call-1", DecisionAllowAlways, owner) {
		t.Fatal("answer refused")
	}
	if got := <-result; got != "allowAlways "+receiptID {
		t.Fatalf("result = %q", got)
	}

	receipt, err := auditlog.GetReceipt(auditlog.ShortCodeFor(receiptID), "telegram-group:-100123")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "approved_always" || receipt.Requester.ID != "777" ||
		receipt.Requester.Role != "member" || receipt.Decider.ID != "42" ||
		receipt.Tool != "bash" || receipt.ArgsHash == "" || receipt.ExpiresAt.IsZero() ||
		receipt.DecidedAt.IsZero() || !receipt.Forced {
		t.Fatalf("receipt = %+v", receipt)
	}
	if !strings.HasPrefix(receipt.GrantScope, "once:actor=777 chat=-100123 tool=bash") {
		t.Fatalf("forced grant scope = %q, want once-only", receipt.GrantScope)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-secretvalue123") {
		t.Fatalf("receipt leaked a secret value:\n%s", raw)
	}
	if _, _, err := auditlog.Verify(); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}

func TestReceiptDenyAndExpire(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	manager := NewManager()

	ready := make(chan string, 1)
	done := make(chan string, 1)
	go func() {
		decision, _, err := manager.CreateReceipt(context.Background(), memberRequest("call-deny"), func(id string) { ready <- id })
		if err != nil {
			done <- "error"
			return
		}
		done <- string(decision)
	}()
	denyID := <-ready
	if !manager.AnswerBy("sess-group", "call-deny", DecisionDeny, auditlog.Actor{ID: "42", Role: "owner", Source: "telegram"}) {
		t.Fatal("deny refused")
	}
	if got := <-done; got != "deny" {
		t.Fatalf("decision = %q", got)
	}
	receipt, err := auditlog.GetReceipt(denyID, "")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "denied" || receipt.GrantScope != "none" || receipt.Decider.ID != "42" {
		t.Fatalf("denied receipt = %+v", receipt)
	}

	req := memberRequest("call-expire")
	req.Timeout = 20 * time.Millisecond
	_, expireID, err := manager.CreateReceipt(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "no answer within") {
		t.Fatalf("expire err = %v", err)
	}
	receipt, err = auditlog.GetReceipt(expireID, "")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "expired" || receipt.GrantScope != "none" || receipt.Decider.ID != "none" {
		t.Fatalf("expired receipt = %+v", receipt)
	}
}

// A standing grant short-circuits the prompt but not the receipt.
func TestReceiptStandingGrant(t *testing.T) {
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	manager := NewManager()
	manager.SeedAlwaysScoped("u42:c42", "write")
	decision, receiptID, err := manager.CreateReceipt(context.Background(), Request{
		SessionID: "sess-owner", RequestID: "call-2", Tool: "write", PermKey: "write",
		Scope: "u42:c42", AuditScope: "owner", ChatID: "42",
		Requester: auditlog.Actor{ID: "42", Role: "owner", Source: "telegram"},
		Args:      map[string]any{"path": "notes.txt", "content": "file body"},
		Timeout:   time.Second,
	}, func(string) { t.Error("ready ran for a standing grant; no prompt should render") })
	if err != nil || decision != "allowAlways" {
		t.Fatalf("decision = %q, err = %v", decision, err)
	}
	receipt, err := auditlog.GetReceipt(receiptID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != "approved_always" || receipt.Decider.ID != "standing-grant" ||
		!strings.HasPrefix(receipt.GrantScope, "always:actor=42 chat=42 tool=write") {
		t.Fatalf("standing receipt = %+v", receipt)
	}
	if strings.Contains(receipt.ArgsPreview, "file body") {
		t.Fatalf("args preview carried content: %q", receipt.ArgsPreview)
	}
}
