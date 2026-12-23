package coordinator

import (
	"strings"
	"testing"

	"ceraa/harness/followthrough"
	"ceraa/harness/llm"
)

// The goal block and the run's nudges ride the same request, so neither may
// erase the other: a budget notice must not drop the goal's facts, and
// refreshing the goal must not drop a stop notice.
func TestGoalTailRidesWithTheRunNudges(t *testing.T) {
	r := &Runner{}
	r.setGoalTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "You are working on: ship it."})
	r.setPromptTail(llm.Item{Kind: "text", Role: llm.RoleUser, Text: "Stop working and report now."})
	items := r.promptTailItems()
	if len(items) != 2 || items[0].Text != "You are working on: ship it." || items[1].Text != "Stop working and report now." {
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

// The follow-through block rides the same ephemeral tail as the goal
// block, past the cache seam, and survives the goal block clearing:
// the commitments it names belong to blocked or finished goals.
func TestFollowThroughTailRidesPastSeamAndDedupes(t *testing.T) {
	registry := t.TempDir() + "/followthrough.json"
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "")
	store := followthrough.NewStore(registry, followthrough.DefaultPolicy())
	if _, err := store.CreateItem(followthrough.Item{
		OwnerScope: "owner", SessionID: "s1", Title: "Ship the fix",
		State: followthrough.StateWatching, BlockerSummary: "waiting on the runner",
		SourceKind: followthrough.SourceGoal, SourceID: "session:s1",
	}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: RunnerConfig{SessionID: "s1", Scope: "owner"}}
	r.refreshFollowThroughTail(nil)
	items := r.promptTailItems()
	if len(items) != 1 || !strings.Contains(items[0].Text, "Things still open from earlier:") ||
		!strings.Contains(items[0].Text, "Ship the fix") {
		t.Fatalf("follow-through block did not ride the tail: %+v", items)
	}
	// The tail is ephemeral and not persisted, so unchanged state
	// rides every request or the model never sees it on later steps.
	r.refreshFollowThroughTail(nil)
	if items := r.promptTailItems(); len(items) != 1 {
		t.Fatalf("unchanged follow-through block did not ride again: %+v", items)
	}
	// An unresolved scope sees nothing: fail-closed, never owner by
	// default.
	blind := &Runner{cfg: RunnerConfig{SessionID: "s1"}}
	blind.refreshFollowThroughTail(nil)
	if items := blind.promptTailItems(); len(items) != 0 {
		t.Fatalf("unresolved scope saw owner follow-through: %+v", items)
	}
	r.clearPromptTail()
	if items := r.promptTailItems(); len(items) != 0 {
		t.Fatalf("run end clears the follow-through block: %+v", items)
	}
}
