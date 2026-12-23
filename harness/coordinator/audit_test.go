package coordinator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/permission"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal/auditlog"
)

// A gated tool call leaves both records an admin needs: the permission
// decision (who was asked, what was decided) and the tool outcome, each
// attributed to the run's actor, chat and scope, with arguments redacted.
func TestPermissionAndToolEventsAreAudited(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CERAA_AUDIT_FILE", auditPath)

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{
		reg: tool.DefaultRegistry(), store: store, opMgr: operation.New(nil),
		cfg: RunnerConfig{
			SessionID: "audit-session", ChatID: "-100123",
			ActorID: "777", ActorRole: "member", ActorSource: "telegram",
			NeedsAuthorization: func(string, map[string]any) bool { return true },
			AuthorizeTool: func(ctx context.Context, callID, name string, args map[string]any) (bool, error) {
				// The real permission manager, answered deny by the
				// owner: the receipt it mints must link the decision
				// and the blocked tool outcome below.
				manager := permission.NewManager()
				decision, _, err := manager.CreateReceipt(ctx, permission.Request{
					SessionID: "audit-session", RequestID: callID, Tool: name, PermKey: name,
					Scope: "u777:c-100123", AuditScope: "telegram-group:-100123", ChatID: "-100123",
					Requester: auditlog.Actor{ID: "777", Role: "member", Source: "telegram"},
					Args:      args, Forced: true, Timeout: time.Second,
				}, func(string) {
					manager.AnswerBy("audit-session", callID, "deny",
						auditlog.Actor{ID: "42", Role: "owner", Source: "telegram"})
				})
				return decision == "allowOnce" || decision == "allowAlways", err
			},
		},
	}
	sess := &sessionstore.Session{ID: "audit-session", Version: 2}
	prepared, results, _, err := runner.prepareTools(context.Background(), sess, "run-audit", []llm.StreamedToolCall{
		{ID: "call-1", Name: "bash", Arguments: `{"command":"echo api_key=sk-ant-1234567890abcdefghij"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 0 || !strings.Contains(results["call-1"], "user did not allow that") {
		t.Fatalf("prepared = %d, results = %#v", len(prepared), results)
	}

	// A completed call records its outcome and duration the same way.
	sess.Operations = append(sess.Operations, sessionstore.Operation{
		ID: "call-2", Tool: "read", Args: map[string]any{"path": "README.md"},
		Status: sessionstore.StatusRunning, RunID: "run-audit",
	})
	if err := runner.persistResult(sess, "run-audit", operation.ResultEvent{
		OpID: "call-2", Status: operation.StatusCompleted, WallTime: 42 * time.Millisecond,
	}, "file body that must not be audited"); err != nil {
		t.Fatal(err)
	}

	events, err := auditlog.Read(auditlog.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	byType := map[string]auditlog.Event{}
	for _, e := range events {
		byType[e.Type] = e
		if e.Actor.ID != "777" || e.Actor.Role != "member" || e.ChatID != "-100123" ||
			e.Scope != "telegram-group:-100123" || e.SessionID != "audit-session" ||
			(e.RunID != "run-audit" && e.Type != "approval.requested" && e.Type != "approval.decided") {
			t.Fatalf("event attribution wrong: %+v", e)
		}
	}
	decision, ok := byType["permission.decision"]
	if !ok || decision.Outcome != "denied" || decision.Tool != "bash" || decision.Detail["args_hash"] == "" {
		t.Fatalf("permission decision event = %+v", decision)
	}
	if _, ok := byType["tool.failed"]; !ok {
		t.Fatalf("denied tool outcome missing: %+v", byType)
	}
	completed, ok := byType["tool.completed"]
	if !ok || completed.DurationMS != 42 || completed.Tool != "read" {
		t.Fatalf("completed tool event = %+v", completed)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"sk-ant-1234567890abcdefghij", "file body that must not be audited"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("audit log leaked %q:\n%s", leaked, raw)
		}
	}
	if _, _, err := auditlog.Verify(); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
	// The receipt folds the whole story: member requested, owner
	// denied, nothing ran, and the run id links in from the
	// coordinator's decision event.
	receipts, err := auditlog.ListReceipts(auditlog.ReceiptFilter{Scope: "telegram-group:-100123"})
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 || receipts[0].Status != "denied" ||
		receipts[0].Requester.ID != "777" || receipts[0].Decider.ID != "42" ||
		receipts[0].ToolOutcome != "not_run" || receipts[0].RunID != "run-audit" {
		t.Fatalf("receipts = %+v", receipts)
	}
	if decision.Detail["receipt_id"] != receipts[0].ID {
		t.Fatalf("permission.decision not linked to receipt: %+v", decision.Detail)
	}
}
