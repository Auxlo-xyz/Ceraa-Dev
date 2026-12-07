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

// The directive ledger must ride the request tail. At item 1 a ledger change
// (a newly recorded directive, a superseded set) invalidated the provider's
// whole cached prefix and left only the system prompt and tool catalogue
// cached, which is what dropped the session cache hit rate.
func TestDirectiveLedgerRidesTheTailBeforeGoalAndNudges(t *testing.T) {
	r := &Runner{}
	r.directiveBlock = "Standing user directives: keep it short"
	r.setGoalTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Active goal: ship it"})
	r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Stop working and report now."})
	items := r.promptTailItems()
	if len(items) != 3 || items[0].Text != "Standing user directives: keep it short" || items[1].Text != "Active goal: ship it" || items[2].Text != "Stop working and report now." {
		t.Fatalf("ledger, goal and nudge must ride in that order: %+v", items)
	}
	r.directiveBlock = ""
	if items := r.promptTailItems(); len(items) != 2 || items[0].Text != "Active goal: ship it" {
		t.Fatalf("an empty ledger adds nothing: %+v", items)
	}
}
