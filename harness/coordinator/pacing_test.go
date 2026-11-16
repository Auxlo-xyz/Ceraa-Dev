package coordinator

import (
	"testing"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/llm"
)

func TestPacingFooterCarriesTheRunFacts(t *testing.T) {
	dir := t.TempDir()
	store, err := goal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(goal.GlobalKey, goal.Goal{
		Objective:         "ship it",
		Status:            goal.StatusActive,
		RunBudgetDuration: 15 * time.Minute,
		Todos: []goal.Todo{
			{Content: "a", Status: goal.TodoPending, Priority: "high"},
			{Content: "b", Status: goal.TodoPending, Priority: "low"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	acc := newRunAccounting(llm.ModelMetadata{}, true)
	acc.requests = 14
	acc.cost = llm.CostInfo{TotalUSD: 0.42, Known: true}
	p := &runPacing{
		start:      time.Now().Add(-6*time.Minute - 40*time.Second),
		accounting: acc,
		goalDir:    dir,
	}
	got := p.footer(30)
	want := "[pacing: elapsed=6m40s/15m00s step=14/30 cost=$0.42 remaining_todos=2(1_high)]"
	if got != want {
		t.Fatalf("footer:\ngot  %s\nwant %s", got, want)
	}
	// No step budget configured: the denominator is simply absent.
	noBudget := &runPacing{start: time.Now(), goalDir: dir}
	if got := noBudget.footer(0); got == want {
		t.Fatalf("footer with no budget must differ: %s", got)
	}
	if got := noBudget.footer(0); got == "" {
		t.Fatal("footer is never empty: elapsed always exists")
	}
}

func TestPacingFooterSurvivesNoGoal(t *testing.T) {
	p := newRunPacing(newRunAccounting(llm.ModelMetadata{}, true), t.TempDir())
	got := p.footer(0)
	if got == "" {
		t.Fatal("footer must still report elapsed")
	}
	if got != "[pacing: elapsed=0m00s step=0]" {
		t.Fatalf("unexpected footer without a goal: %s", got)
	}
}
