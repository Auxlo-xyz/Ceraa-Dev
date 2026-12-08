package coordinator

import (
	"testing"

	"ceraa/harness/llm"
)

// The goal block and the run's nudges ride the same request, so neither may
// erase the other: a budget notice must not drop the goal's facts, and
// refreshing the goal must not drop a stop notice.
func TestGoalTailRidesWithTheRunNudges(t *testing.T) {
	r := &Runner{}
	r.setGoalTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Active goal: ship it"})
	r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Stop working and report now."})
	items := r.promptTailItems()
	if len(items) != 2 || items[0].Text != "Active goal: ship it" || items[1].Text != "Stop working and report now." {
		t.Fatalf("goal block and nudge must both ride: %+v", items)
	}
	r.setGoalTail()
	if items := r.promptTailItems(); len(items) != 1 || items[0].Text != "Stop working and report now." {
		t.Fatalf("a finished goal clears its block, the nudge stays: %+v", items)
	}
	r.clearPromptTail()
	if items := r.promptTailItems(); len(items) != 0 {
		t.Fatalf("run end clears everything: %+v", items)
	}
}
