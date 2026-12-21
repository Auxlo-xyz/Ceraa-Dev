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
func TestGoalTerminalStatusWinsOverObjectiveAndPlan(t *testing.T) {
	dir := t.TempDir()
	spec := func(args map[string]any) operation.Spec {
		base := map[string]any{"goal_dir": dir, "session_id": "s"}
		for k, v := range args {
			base[k] = v
		}
		return operation.Spec{Type: "goal", Args: base}
	}
	if _, err := runGoal(spec(map[string]any{"objective": "ship it", "plan": "- build"})); err != nil {
		t.Fatal(err)
	}
	// Exact regression: redeclaring objective and plan alongside
	// status completed must close the goal, not reset it to active.
	for _, status := range []string{"completed", "paused", "blocked"} {
		out, err := runGoal(spec(map[string]any{
			"objective": "ship it", "plan": "- build\n- test",
			"status": status, "reason": "done waiting",
		}))
		if err != nil {
			t.Fatal(err)
		}
		var got goal.Goal
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			// Completion may wrap the goal with a fold note.
			var wrapped struct {
				Goal goal.Goal `json:"goal"`
			}
			if err := json.Unmarshal([]byte(out), &wrapped); err != nil {
				t.Fatal(err)
			}
			got = wrapped.Goal
		}
		if string(got.Status) != status || got.Objective != "ship it" || got.Plan != "- build\n- test" || got.Reason != "done waiting" {
			t.Fatalf("status %s got %+v", status, got)
		}
	}
	if !strings.Contains((&GoalTool{}).Description(), "wins over objective/plan") {
		t.Fatal("description must state status precedence")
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
