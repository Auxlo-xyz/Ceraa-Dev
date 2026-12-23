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
	})
	out, err := tt.run(context.Background(), operationSpec(sp))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "Background task started.") || !strings.Contains(out, "Task id: task-a") {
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

// Without a delivery hook, delegation must refuse rather than run a child
// whose report nobody would read, and the refusal must not offer a
// foreground alternative: there is none, on any surface.
func TestBackgroundSubagentRefusesWithoutDeliver(t *testing.T) {
	factory := newStubFactory()
	tt := taskTool(factory)
	tt.Deliver = nil
	sp := spec(t, tt, map[string]any{
		"subagent_type": "explore", "description": "scan", "prompt": "look",
	})
	_, err := tt.run(context.Background(), operationSpec(sp))
	if err == nil {
		t.Fatal("delegation ran without a delivery hook")
	}
	if strings.Contains(err.Error(), "foreground") {
		t.Errorf("the refusal offers a foreground option that must not exist: %v", err)
	}
	if factory.issued != 0 {
		t.Errorf("a refused delegation still created a child session")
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
	})
	if _, err := tt.run(context.Background(), operationSpec(sp)); err != nil {
		t.Fatalf("run: %v", err)
	}
	select {
	case done := <-delivered:
		if done.State != "failed" || !strings.Contains(done.Final, "did not finish") && !strings.Contains(done.Final, "deadline exceeded") {
			t.Fatalf("failure completion = %+v", done)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a failed background child delivered nothing")
	}
}

// The model has no foreground option: the schema does not carry the flag,
// and a stale call that still passes it, either way, runs in the background.
func TestSubagentSchemaHasNoBackgroundFlag(t *testing.T) {
	tt := taskTool(newStubFactory())
	props, _ := tt.Schema()["properties"].(map[string]any)
	if _, ok := props["run_in_background"]; ok {
		t.Fatal("the schema still offers run_in_background")
	}
	for _, stale := range []bool{true, false} {
		factory := newStubFactory()
		factory.next = &stubSubagent{final: "done", requests: 1}
		tool := taskTool(factory)
		delivered := deliveries(tool)
		sp := spec(t, tool, map[string]any{
			"subagent_type": "explore", "description": "scan", "prompt": "look",
			"run_in_background": stale,
		})
		out, err := tool.run(context.Background(), operationSpec(sp))
		if err != nil {
			t.Fatalf("stale flag %v: %v", stale, err)
		}
		if !strings.Contains(out, "Background task started.") {
			t.Errorf("stale flag %v did not ack as running:\n%s", stale, out)
		}
		if done := nextDelivery(t, delivered); done.State != "completed" {
			t.Errorf("stale flag %v delivered as %q, want completed", stale, done.State)
		}
	}
}
