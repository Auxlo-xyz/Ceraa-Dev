package tool

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A background child acks at once, then delivers its report through the
// session hook, and the slot is free again by the time it does.
func TestBackgroundSubagentAcksThenDelivers(t *testing.T) {
	factory := newStubFactory()
	factory.next = &stubSubagent{final: "found the routes", requests: 2}
	tt := taskTool(factory)
	delivered := make(chan TaskCompletion, 1)
	tt.Deliver = func(c TaskCompletion) { delivered <- c }
	sp := spec(t, tt, map[string]any{
		"subagent_type": "explore", "description": "scan", "prompt": "look",
		"run_in_background": true,
	})
	out, err := tt.run(context.Background(), operationSpec(sp))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, `state="running"`) || !strings.Contains(out, `id="task-a"`) {
		t.Fatalf("the ack does not identify the running task:\n%s", out)
	}
	select {
	case done := <-delivered:
		if done.ID != "task-a" || done.Kind != "explore" || done.State != "completed" || done.Requests != 2 || done.Final != "found the routes" {
			t.Fatalf("completion = %+v", done)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the background child never delivered its report")
	}
	if got := tt.LiveCount(); got != 0 {
		t.Errorf("live children after delivery = %d, want 0", got)
	}
}

// Without a delivery hook, background mode must refuse rather than run a
// child whose report nobody would read.
func TestBackgroundSubagentRefusesWithoutDeliver(t *testing.T) {
	factory := newStubFactory()
	tt := taskTool(factory)
	sp := spec(t, tt, map[string]any{
		"subagent_type": "explore", "description": "scan", "prompt": "look",
		"run_in_background": true,
	})
	if _, err := tt.run(context.Background(), operationSpec(sp)); err == nil {
		t.Fatal("background ran without a delivery hook")
	}
	if got := tt.LiveCount(); got != 0 {
		t.Errorf("a refused background child leaked its slot: %d", got)
	}
}

// A failed child still reports, as a failure, instead of vanishing.
func TestBackgroundSubagentDeliversFailure(t *testing.T) {
	factory := newStubFactory()
	factory.next = &stubSubagent{err: context.DeadlineExceeded}
	tt := taskTool(factory)
	delivered := make(chan TaskCompletion, 1)
	tt.Deliver = func(c TaskCompletion) { delivered <- c }
	sp := spec(t, tt, map[string]any{
		"subagent_type": "general", "description": "doomed", "prompt": "go",
		"run_in_background": true,
	})
	if _, err := tt.run(context.Background(), operationSpec(sp)); err != nil {
		t.Fatalf("run: %v", err)
	}
	select {
	case done := <-delivered:
		if done.State != "failed" || !strings.Contains(done.Final, "deadline exceeded") {
			t.Fatalf("failure completion = %+v", done)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a failed background child delivered nothing")
	}
}
