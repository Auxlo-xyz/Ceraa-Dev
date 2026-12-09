package inbox

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestSubmitTaskResultValidatesItsReport(t *testing.T) {
	in, err := New(context.Background(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Stop()
	ctx := context.Background()

	good, _ := json.Marshal(map[string]any{"task_id": "task-a", "kind": "explore", "state": "completed", "final": "found it"})
	if err := in.Submit(ctx, Submission{ID: "task:task-a", Kind: KindTaskResult, Payload: good, Received: time.Now()}); err != nil {
		t.Fatalf("a complete report was rejected: %v", err)
	}

	empty, _ := json.Marshal(map[string]any{"task_id": "task-b", "final": "  "})
	if err := in.Submit(ctx, Submission{ID: "task:task-b", Kind: KindTaskResult, Payload: empty, Received: time.Now()}); err == nil {
		t.Fatal("an empty report was accepted")
	}

	nameless, _ := json.Marshal(map[string]any{"final": "orphan"})
	if err := in.Submit(ctx, Submission{ID: "task:nameless", Kind: KindTaskResult, Payload: nameless, Received: time.Now()}); err == nil {
		t.Fatal("a report without a task id was accepted")
	}
}

// The stable id is the dedup contract: a redelivered report must not append
// twice to the parent's transcript.
func TestTaskResultDedupesByID(t *testing.T) {
	in, err := New(context.Background(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Stop()
	ctx := context.Background()
	payload, _ := json.Marshal(map[string]any{"task_id": "task-a", "final": "once"})
	sub := Submission{ID: "task:task-a", Kind: KindTaskResult, Payload: payload, Received: time.Now()}
	if err := in.Submit(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if err := in.Submit(ctx, sub); err != nil {
		t.Fatal(err)
	}
	got := 0
	for {
		select {
		case out := <-in.Output():
			if out.Kind == KindTaskResult {
				got++
			}
			continue
		default:
		}
		break
	}
	if got != 1 {
		t.Fatalf("task results delivered = %d, want 1", got)
	}
}
