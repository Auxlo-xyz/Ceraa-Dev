package sessionstore

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/redact"
)

// The watermark must never let new, changed, or newly-sensitive
// content reach disk unredacted: appended entries, in-place edits
// (including through a shared args map), and literal registrations
// after an earlier save all force redaction.
func TestRedactWatermarkCoversNewChangedAndNewLiteral(t *testing.T) {
	redact.ResetLiterals()
	defer redact.ResetLiterals()
	store, err := newTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"command": "echo first-secret-value"}
	sess := &Session{
		ID:       "watermark",
		Messages: []Message{{Role: llm.RoleUser, Content: "token is first-secret-value here"}},
		Operations: []Operation{
			{ID: "op1", Tool: "bash", Args: args, Status: StatusCompleted},
		},
	}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	// Nothing registered yet, so the value stands. Registering it
	// must force the next save to re-redact the old field even
	// though the field itself did not change.
	redact.RegisterLiteral("first-secret-value")
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sess.Messages[0].Content, "first-secret-value") {
		t.Fatalf("new literal did not re-redact old content: %q", sess.Messages[0].Content)
	}
	if strings.Contains(sess.Operations[0].Args["command"].(string), "first-secret-value") {
		t.Fatalf("new literal did not re-redact old args: %v", sess.Operations[0].Args)
	}
	// In-place mutation through the shared map is a change.
	sess.Operations[0].Args["command"] = "echo first-secret-value again"
	sess.Messages = append(sess.Messages, Message{Role: llm.RoleUser, Content: "appended first-secret-value"})
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sess.Operations[0].Args["command"].(string), "first-secret-value") {
		t.Fatalf("in-place args mutation not redacted: %v", sess.Operations[0].Args)
	}
	if strings.Contains(sess.Messages[1].Content, "first-secret-value") {
		t.Fatalf("appended message not redacted: %q", sess.Messages[1].Content)
	}
	loaded, err := store.Load("watermark")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range loaded.Messages {
		if strings.Contains(m.Content, "first-secret-value") {
			t.Fatalf("persisted content carries the literal: %q", m.Content)
		}
	}
}

func TestOperationIndexAppendReplaceDuplicate(t *testing.T) {
	sess := &Session{Operations: []Operation{{ID: "a"}, {ID: "b"}, {ID: "a"}}}
	if got := sess.OperationIndex("a"); got != 0 {
		t.Fatalf("duplicate id index = %d, want first match 0", got)
	}
	if got := sess.OperationIndex("missing"); got != -1 {
		t.Fatalf("missing index = %d, want -1", got)
	}
	sess.Operations = append(sess.Operations, Operation{ID: "c"})
	if got := sess.OperationIndex("c"); got != 3 {
		t.Fatalf("appended index = %d, want 3", got)
	}
	// Fold-style replacement with a fresh backing array.
	sess.Operations = []Operation{{ID: "c"}, {ID: "d"}}
	if got := sess.OperationIndex("c"); got != 0 {
		t.Fatalf("replaced index = %d, want 0", got)
	}
	if got := sess.OperationIndex("a"); got != -1 {
		t.Fatalf("pruned index = %d, want -1", got)
	}
}

func TestRunEventSequenceSurvivesPrune(t *testing.T) {
	sess := &Session{}
	sess.AppendRunEvent(RunEvent{Type: "run.started", RunID: "r1"})
	sess.AppendRunEvent(RunEvent{Type: "run.finished", RunID: "r1"})
	last := sess.RunEvents[len(sess.RunEvents)-1].Seq
	sess.RunEvents = sess.RunEvents[:0]
	sess.AppendRunEvent(RunEvent{Type: "run.started", RunID: "r2"})
	if sess.RunEvents[0].Seq <= last {
		t.Fatalf("sequence reused after prune: %d <= %d", sess.RunEvents[0].Seq, last)
	}
}
