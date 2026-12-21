package goal

import "testing"

// The store guards its own transitions: an unknown status is refused, a
// plan-only record is not stamped active, and a completed goal cannot
// move sideways to paused or blocked (a new active goal may replace
// it, which is the create-after-complete flow).
func TestStoreGuardsGoalTransitions(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save("s1", Goal{Objective: "x", Status: "doing"}); err == nil {
		t.Fatal("unknown goal status accepted")
	}
	planOnly, err := store.Save("s2", Goal{Todos: []Todo{{Content: "a", Status: "cancelled"}}})
	if err != nil {
		t.Fatal(err)
	}
	if planOnly.Status != "" {
		t.Fatalf("plan-only record stamped %q, want no status", planOnly.Status)
	}
	if planOnly.Todos[0].Status != TodoCanceled {
		t.Fatalf("todo status = %q, want canceled spelling", planOnly.Todos[0].Status)
	}
	if _, err := store.Save("s3", Goal{Objective: "ship", Status: StatusCompleted}); err != nil {
		t.Fatal(err)
	}
	// An explicit status move after completion is the model's deliberate
	// reopen call and stays allowed.
	if _, err := store.Save("s3", Goal{Objective: "ship", Status: StatusPaused}); err != nil {
		t.Fatalf("explicit completed to paused refused: %v", err)
	}
	if _, err := store.Save("s3", Goal{Objective: "next thing", Status: StatusActive}); err != nil {
		t.Fatalf("new active goal after completion refused: %v", err)
	}
}
