package compaction

import (
	"fmt"
	"testing"

	"ceraa/harness/sessionstore"
)

// Fold pruning drops events of pruned runs and old terminal
// attempts, and never touches kept-run events or open attempts.
func TestPruneRunEventsAndAttempts(t *testing.T) {
	sess := &sessionstore.Session{}
	for i := 0; i < runKeep+5; i++ {
		id := fmt.Sprintf("run-%d", i)
		sess.Runs = append(sess.Runs, sessionstore.Run{ID: id})
		sess.RunEvents = append(sess.RunEvents,
			sessionstore.RunEvent{Type: "run.started", RunID: id},
			sessionstore.RunEvent{Type: "run.finished", RunID: id})
	}
	for i := 0; i < attemptKeep+10; i++ {
		sess.Attempts = append(sess.Attempts, sessionstore.Attempt{
			ID: fmt.Sprintf("old-%d", i), RunID: "run-0", Outcome: sessionstore.OutcomeSucceeded,
		})
	}
	liveRun := sess.Runs[len(sess.Runs)-1].ID
	sess.Attempts = append(sess.Attempts,
		sessionstore.Attempt{ID: "pending", RunID: liveRun, Outcome: sessionstore.OutcomePending},
		sessionstore.Attempt{ID: "blocked", RunID: "run-0", Outcome: sessionstore.OutcomeBlocked},
	)
	pruneRunHistory(sess)
	if len(sess.Runs) != runKeep {
		t.Fatalf("runs = %d, want %d", len(sess.Runs), runKeep)
	}
	for _, event := range sess.RunEvents {
		if event.RunID == "run-0" {
			t.Fatalf("event for pruned run kept: %+v", event)
		}
	}
	if len(sess.RunEvents) != runKeep*2 {
		t.Fatalf("events = %d, want %d", len(sess.RunEvents), runKeep*2)
	}
	seen := map[string]bool{}
	terminal := 0
	for _, attempt := range sess.Attempts {
		seen[attempt.ID] = true
		if attempt.Outcome == sessionstore.OutcomeSucceeded {
			terminal++
		}
	}
	if !seen["pending"] || !seen["blocked"] {
		t.Fatalf("open attempts pruned: %v", seen)
	}
	if terminal != attemptKeep {
		t.Fatalf("terminal attempts = %d, want %d", terminal, attemptKeep)
	}
}
