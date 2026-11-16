package coordinator

import (
	"fmt"
	"strings"
	"time"

	"ceraa/harness/goal"
)

// runPacing carries one run's wall-clock, request and cost state for the
// pacing footer and the thrash detector.
//
// The footer is ephemeral by design. It is appended after the cached prefix on
// every request and never written to the session, so a moving clock never
// costs a cache hit: the request stays the previous one plus a suffix, which
// is the same property the once-per-run memory tail relies on. The reason no
// timestamp may ever reach systemPromptParts.
type runPacing struct {
	start      time.Time
	accounting *runAccounting
	goalDir    string
}

func newRunPacing(accounting *runAccounting, goalDir string) *runPacing {
	return &runPacing{start: time.Now(), accounting: accounting, goalDir: goalDir}
}

// loadGoal reads the active goal, or ok=false when there is none: no goal
// directory wired, no store, no goal, or a read failure. Pacing is
// informational and never fatal, so a hiccup in the goal store costs the
// footer a field, not the run a step.
func (p *runPacing) loadGoal() (goal.Goal, bool) {
	if p.goalDir == "" {
		return goal.Goal{}, false
	}
	store, err := goal.New(p.goalDir)
	if err != nil {
		return goal.Goal{}, false
	}
	value, ok, err := store.Load(goal.GlobalKey)
	if err != nil || !ok {
		return goal.Goal{}, false
	}
	return value, true
}

// footer renders the per-request pacing line: wall clock against the goal's
// run budget, requests and cost against the run, and the open plan it is
// working through. Fields the run has no source for are simply absent.
func (p *runPacing) footer(stepBudget int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[pacing: elapsed=%s", formatClock(time.Since(p.start)))
	value, hasGoal := p.loadGoal()
	if hasGoal && value.RunBudgetDuration > 0 {
		fmt.Fprintf(&b, "/%s", formatClock(value.RunBudgetDuration))
	}
	if stepBudget > 0 {
		fmt.Fprintf(&b, " step=%d/%d", p.requests(), stepBudget)
	} else {
		fmt.Fprintf(&b, " step=%d", p.requests())
	}
	if p.accounting != nil {
		if cost := p.accounting.Cost(); cost.Known && cost.TotalUSD > 0 {
			fmt.Fprintf(&b, " cost=$%.2f", cost.TotalUSD)
		}
	}
	if hasGoal {
		remaining, high := countRemaining(value.Todos)
		if remaining > 0 {
			fmt.Fprintf(&b, " remaining_todos=%d(%d_high)", remaining, high)
		}
	}
	b.WriteString("]")
	return b.String()
}

// requests counts the model requests this run has spent so far.
func (p *runPacing) requests() int {
	if p.accounting == nil {
		return 0
	}
	return p.accounting.requests
}

// countRemaining tallies the plan items still open and how many of those are
// high priority.
func countRemaining(todos []goal.Todo) (remaining, high int) {
	for _, t := range todos {
		if t.Status == goal.TodoPending || t.Status == goal.TodoInProgress {
			remaining++
			if t.Priority == "high" {
				high++
			}
		}
	}
	return remaining, high
}

// formatClock renders a duration the way a run budget reads: 6m40s, 15m00s.
func formatClock(d time.Duration) string {
	d = d.Round(time.Second)
	minutes := int(d / time.Minute)
	seconds := int(d/time.Second) % 60
	return fmt.Sprintf("%dm%02ds", minutes, seconds)
}
