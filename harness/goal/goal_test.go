package goal

import (
	"strings"
	"testing"
	"time"
)

func TestGoalStoreLifecycle(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, exists, err := store.Load("session"); err != nil || exists {
		t.Fatalf("load empty: exists=%t err=%v", exists, err)
	}
	value := Goal{Objective: "finish the migration", Status: StatusActive}
	if _, err := store.Save("session", value); err != nil {
		t.Fatal(err)
	}
	loaded, exists, err := store.Load("session")
	if err != nil || !exists || loaded.Objective != value.Objective {
		t.Fatalf("loaded=%+v exists=%t err=%v", loaded, exists, err)
	}
	loaded.Status = StatusCompleted
	if _, err := store.Save("session", loaded); err != nil {
		t.Fatal(err)
	}
	loaded, _, _ = store.Load("session")
	if loaded.Status != StatusCompleted {
		t.Fatalf("status=%s", loaded.Status)
	}
}

func TestGoalCarriesAPlan(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	value := Goal{
		Objective: "cut token cost",
		Status:    StatusActive,
		Todos: []Todo{
			{Content: "measure baseline", Status: TodoCompleted, Priority: "high"},
			{Content: "ship the cache fix", Status: TodoInProgress, Priority: "medium"},
			{Content: "drop the flaky probe", Status: TodoCanceled, Priority: "low"},
		},
	}
	if _, err := store.Save("session", value); err != nil {
		t.Fatal(err)
	}
	loaded, exists, err := store.Load("session")
	if err != nil || !exists {
		t.Fatalf("exists=%t err=%v", exists, err)
	}
	if len(loaded.Todos) != 3 {
		t.Fatalf("plan lost on round trip: %+v", loaded.Todos)
	}
	if Render(nil) != "Nothing on the plan yet." {
		t.Fatalf("empty render: %q", Render(nil))
	}
	want := "Doing now: ship the cache fix (medium priority)\n" +
		"Done: measure baseline (high priority)\n" +
		"Dropped: drop the flaky probe (low priority)"
	if got := Render(loaded.Todos); got != want {
		t.Fatalf("render:\ngot  %q\nwant %q", got, want)
	}
}

func TestRenderLocked(t *testing.T) {
	if got := (Goal{}).RenderLocked(); got != "" {
		t.Fatalf("empty goal: %q", got)
	}
	value := Goal{
		Invariants: []string{"no github anywhere in ceraa", "   "},
		Decisions: []Decision{
			{Choice: "ssh push to gitlab", Rejected: "https token rotation", Why: "rotation churn"},
			{Choice: "vendored faze"},
		},
	}
	want := "- Must hold: no github anywhere in ceraa\n" +
		"- Decided: ssh push to gitlab, not https token rotation, because rotation churn\n" +
		"- Decided: vendored faze"
	if got := value.RenderLocked(); got != want {
		t.Fatalf("render:\ngot  %q\nwant %q", got, want)
	}
}

func TestRenderTriageSurfacesUnblockers(t *testing.T) {
	todos := []Todo{
		{Content: "write the release notes", Status: TodoPending, Priority: "low"},
		{Content: "ship the cache fix", Status: TodoPending, Priority: "medium"},
		{Content: "merge the branch", Status: TodoPending, Priority: "low", BlockedBy: []string{"ship the cache fix"}},
	}
	got := Render(todos)
	lines := strings.Split(got, "\n")
	if !strings.HasPrefix(lines[0], "Still to do: ship the cache fix") {
		t.Fatalf("the item that unblocks the most work should lead:\n%s", got)
	}
	if !strings.Contains(got, "Still to do: merge the branch (low priority; waiting on ship the cache fix)") {
		t.Fatalf("blocked-by annotation missing:\n%s", got)
	}
}

func TestRenderCarriesLockFacts(t *testing.T) {
	todos := []Todo{{Content: "probe the api", Status: TodoPending, Priority: "high", CriticalPath: true, TimeboxMinutes: 45}}
	want := "Still to do: probe the api (high priority; other work waits on this; about 45 minutes)"
	if got := Render(todos); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestRenderTriageHeader(t *testing.T) {
	if got := RenderTriageHeader(Goal{}); got != "" {
		t.Fatalf("zero goal: %q", got)
	}
	deadline := time.Now().Add(45 * time.Minute)
	value := Goal{
		CreatedAt:         time.Now().Add(-2*time.Hour - 13*time.Minute),
		Deadline:          &deadline,
		RunBudgetDuration: 15 * time.Minute,
	}
	got := RenderTriageHeader(value)
	if !strings.HasPrefix(got, "Started 2 hours 13 minutes ago; deadline in 45 minutes; time set aside for this run: 15 minutes") {
		t.Fatalf("header: %q", got)
	}
}

// RenderPin is the deterministic block a fold must carry verbatim. It exists
// because RenderLocked alone covered invariants and decisions, so a goal with
// an objective and a plan but neither locked nothing, and every fold
// re-summarised away the parts that pin the work.
func TestRenderPinCarriesTheWholeGoal(t *testing.T) {
	deadline := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	g := Goal{
		Objective: "ship the editor",
		Reason:    "users asked",
		Todos: []Todo{
			{Content: "write api", Status: TodoCompleted},
			{Content: "wire ui", Status: TodoInProgress, Priority: "high", CriticalPath: true, BlockedBy: []string{"auth"}, TimeboxMinutes: 30},
		},
		Deadline:          &deadline,
		RunBudgetDuration: 2 * time.Hour,
		Invariants:        []string{"never store plaintext"},
		Decisions:         []Decision{{Choice: "hmac", Rejected: "jwt", Why: "no deps"}},
	}
	pin := g.RenderPin()
	for _, want := range []string{
		"Goal: ship the editor",
		"Why: users asked",
		"- Doing now: wire ui",
		"high priority",
		"other work waits on this",
		"waiting on auth",
		"about 30 minutes",
		"Deadline: 1 December 2026 at 18:00 UTC",
		"Time set aside for this run: 2 hours",
		"- Must hold: never store plaintext",
		"- Decided: hmac, not jwt, because no deps",
	} {
		if !strings.Contains(pin, want) {
			t.Errorf("pin missing %q in:\n%s", want, pin)
		}
	}
	if strings.Contains(pin, "write api") {
		t.Errorf("pin carried a completed todo:\n%s", pin)
	}
	if (Goal{Todos: []Todo{{Content: "x", Status: TodoCompleted}}}).RenderPin() != "" {
		t.Error("a goal that pins nothing must render empty")
	}
}

// PacingVerdict is the continuation gate's read of the goal's own pacing
// facts. A goal whose deadline or run budget is spent stops the run from
// continuing on the model's say-so alone.
func TestPacingVerdictStopsTheSpentFacts(t *testing.T) {
	past := time.Now().Add(-2 * time.Hour).UTC()
	if got := PacingVerdict(Goal{Objective: "ship it", Deadline: &past}); !strings.Contains(got, "The deadline passed") {
		t.Fatalf("a past deadline must stop continuations: %q", got)
	}
	future := time.Now().Add(2 * time.Hour).UTC()
	live := Goal{Objective: "ship it", Deadline: &future, CreatedAt: time.Now().Add(-time.Hour), RunBudgetDuration: 4 * time.Hour}
	if got := PacingVerdict(live); got != "" {
		t.Fatalf("a live goal has room: %q", got)
	}
	budgeted := Goal{Objective: "ship it", CreatedAt: time.Now().Add(-5 * time.Hour), RunBudgetDuration: 4 * time.Hour}
	if got := PacingVerdict(budgeted); !strings.Contains(got, "time set aside for this run is used up") {
		t.Fatalf("a spent run budget must stop continuations: %q", got)
	}
	bare := Goal{Objective: "ship it"}
	if got := PacingVerdict(bare); got != "" {
		t.Fatalf("a goal with no pacing facts never stops: %q", got)
	}
}

// RenderActive is the per-request block for a live goal: shorter than the
// pin, it says in plain words what the work is and carries the open plan,
// hiding completed work. Pacing facts further out than an hour stay out:
// stated every request they turn into deadline talk.
func TestRenderActiveCarriesTheLiveState(t *testing.T) {
	future := time.Now().Add(3 * time.Hour).UTC()
	g := Goal{
		Objective: "ship it",
		CreatedAt: time.Now().Add(-time.Hour),
		Deadline:  &future,
		Todos: []Todo{
			{Content: "write it", Status: TodoPending, Priority: "high"},
			{Content: "test it", Status: TodoInProgress},
			{Content: "done thing", Status: TodoCompleted},
		},
	}
	out := RenderActive(g)
	if !strings.Contains(out, "You are working on: ship it.") {
		t.Fatalf("objective missing: %q", out)
	}
	if strings.Contains(out, "deadline") || strings.Contains(out, "active") {
		t.Fatalf("pacing facts hours out must not ride every request: %q", out)
	}
	if !strings.Contains(out, "Your plan so far:") ||
		!strings.Contains(out, "Still to do: write it") || !strings.Contains(out, "Doing now: test it") {
		t.Fatalf("open plan missing: %q", out)
	}
	if strings.Contains(out, "done thing") {
		t.Fatalf("completed work must not ride every request: %q", out)
	}
}

// Pacing rides the tail only when it is about to matter: under an hour
// left, or already spent. A goal with no plan says nothing about a plan.
func TestRenderActivePacingOnlyWhenUrgent(t *testing.T) {
	soon := time.Now().Add(45 * time.Minute).UTC()
	out := RenderActive(Goal{Objective: "ship it", Deadline: &soon})
	if !strings.Contains(out, "The deadline is in 45 minutes.") {
		t.Fatalf("urgent deadline missing: %q", out)
	}
	if strings.Contains(out, "plan") {
		t.Fatalf("no plan must render no plan line: %q", out)
	}
	past := time.Now().Add(-10 * time.Minute).UTC()
	out = RenderActive(Goal{Objective: "ship it", Deadline: &past, Plan: "write it, then test it"})
	if !strings.Contains(out, "The deadline passed 10 minutes ago.") {
		t.Fatalf("passed deadline missing: %q", out)
	}
	if !strings.Contains(out, "Your plan so far: write it, then test it.") {
		t.Fatalf("one-line plan missing: %q", out)
	}
	out = RenderActive(Goal{
		Objective:         "ship it",
		CreatedAt:         time.Now().Add(-50 * time.Minute),
		RunBudgetDuration: time.Hour,
	})
	if !strings.Contains(out, "About 10 minutes of the time set aside for this run is left.") {
		t.Fatalf("nearly spent run time missing: %q", out)
	}
}

// The block is a state statement, not an instruction: the imperatives come
// from the continuation prompts, and a user turn landing mid-goal is still
// answered like a user turn.
func TestRenderActiveCarriesNoImperative(t *testing.T) {
	g := Goal{Objective: "ship it", Todos: []Todo{{Content: "write it", Status: TodoPending}}}
	out := RenderActive(g)
	for _, word := range []string{"must", "do not", "don't", "now"} {
		if strings.Contains(strings.ToLower(out), word) {
			t.Fatalf("the block must stay state-only, found %q: %q", word, out)
		}
	}
}
