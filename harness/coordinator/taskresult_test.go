package coordinator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ceraa/harness/inbox"
	"ceraa/harness/instruction"
	"ceraa/harness/sessionstore"
)

// A background report lands in the transcript as a synthetic turn the next
// request carries, and the surface is told once it has been saved.
func TestHandleInboxAppendsBackgroundReport(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	var seenID, seenKind string
	var seenState sessionstore.TaskState
	r := &Runner{
		cfg:   RunnerConfig{Inbox: ib},
		store: store,
		cb:    Callbacks{OnTaskResult: func(id, kind string, state sessionstore.TaskState) { seenID, seenKind, seenState = id, kind, state }},
	}
	sess := &sessionstore.Session{ID: "parent", Version: 2}
	payload, _ := json.Marshal(map[string]any{
		"task_id": "task-a", "kind": "explore", "state": "completed", "requests": 4, "final": "found it",
	})
	if err := ib.Submit(context.Background(), inbox.Submission{
		ID: "task:task-a", Kind: inbox.KindTaskResult, Payload: payload, Received: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	drainTaskResults(t, r, sess)
	if len(sess.Messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(sess.Messages))
	}
	content := sess.Messages[0].Content
	for _, want := range []string{"[system note] Background work you started (explore) finished. Its report:", "found it"} {
		if !strings.Contains(content, want) {
			t.Errorf("the report turn is missing %q:\n%s", want, content)
		}
	}
	if !instruction.IsSyntheticUserTurn(content) {
		t.Errorf("the report turn would be treated as the operator's own words:\n%s", content)
	}
	if seenID != "task-a" || seenKind != "explore" || seenState != sessionstore.TaskCompleted {
		t.Errorf("surface callback = %q %q %q", seenID, seenKind, seenState)
	}
	saved, err := store.Load("parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Messages) != 1 {
		t.Errorf("the report was not persisted: %d messages on disk", len(saved.Messages))
	}
}

// drainTaskResults calls handleInbox until the report lands. The inbox hands
// submissions from its enqueue channel to its output asynchronously, so a
// single immediate call can legitimately see nothing.
func drainTaskResults(t *testing.T, r *Runner, sess *sessionstore.Session) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(sess.Messages) == 0 && time.Now().Before(deadline) {
		if _, err := r.handleInbox(context.Background(), sess); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A second delivery of the same report must not append a second turn.
func TestHandleInboxDoesNotDoubleAppendARedeliveredReport(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	r := &Runner{cfg: RunnerConfig{Inbox: ib}, store: store}
	sess := &sessionstore.Session{ID: "parent", Version: 2}
	payload, _ := json.Marshal(map[string]any{"task_id": "task-a", "kind": "explore", "state": "completed", "final": "found it"})
	for i := 0; i < 2; i++ {
		_ = ib.Submit(context.Background(), inbox.Submission{
			ID: "task:task-a", Kind: inbox.KindTaskResult, Payload: payload, Received: time.Now(),
		})
		drainTaskResults(t, r, sess)
	}
	if len(sess.Messages) != 1 {
		t.Fatalf("messages = %d after a redelivered report, want 1", len(sess.Messages))
	}
}
