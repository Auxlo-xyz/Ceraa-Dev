package tool

import (
	"ceraa/harness/goal"
	"ceraa/harness/operation"
	"encoding/json"
	"strings"
	"testing"
)

func TestGoalOneToolPlanStringLifecycle(t *testing.T) {
	dir := t.TempDir()
	spec := func(args map[string]any) operation.Spec {
		base := map[string]any{"goal_dir": dir, "session_id": "s"}
		for k, v := range args {
			base[k] = v
		}
		return operation.Spec{Type: "goal", Args: base}
	}
	out, err := runGoal(spec(map[string]any{"objective": "ship it", "plan": "- build\n- test"}))
	if err != nil {
		t.Fatal(err)
	}
	var got goal.Goal
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Plan != "- build\n- test" || got.Status != goal.StatusActive {
		t.Fatalf("create %v %+v", err, got)
	}
	out, err = runGoal(spec(map[string]any{"status": "blocked", "reason": "waiting"}))
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(out), &got)
	if got.Status != goal.StatusBlocked || got.Reason != "waiting" || got.Plan == "" {
		t.Fatalf("blocked %+v", got)
	}
	out, err = runGoal(spec(nil))
	if err != nil || !strings.Contains(out, "ship it") {
		t.Fatalf("get %v %s", err, out)
	}
}
func TestGoalSchemaHasNoStructuredPlan(t *testing.T) {
	data, _ := json.Marshal((&GoalTool{}).Schema())
	for _, banned := range []string{"todos", "invariants", "decisions"} {
		if strings.Contains(string(data), banned) {
			t.Fatalf("schema %s", data)
		}
	}
	if len(data) > 600 {
		t.Fatalf("schema %d %s", len(data), data)
	}
}
func TestGoalMigratesLegacyStructuredPlan(t *testing.T) {
	g := goal.Goal{Objective: "x", Todos: []goal.Todo{{Content: "build", Status: "pending"}}, Invariants: []string{"keep"}, Decisions: []goal.Decision{{Choice: "a", Why: "b"}}}
	g.MigratePlan()
	for _, want := range []string{"build", "Invariant: keep", "Decision: a"} {
		if !strings.Contains(g.Plan, want) {
			t.Fatalf("plan %q", g.Plan)
		}
	}
	if !strings.Contains(goal.RenderActive(g), "Plan:") {
		t.Fatal("tail")
	}
}
