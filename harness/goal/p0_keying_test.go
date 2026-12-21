package goal_test

import (
	"os"
	"path/filepath"
	"testing"

	"ceraa/harness/goal"
	"ceraa/harness/todo"
	"ceraa/internal/sessiontombstone"
)

// One plan, one record: a model-written plan under SessionKey is
// visible to a raw-id reader and the reverse, legacy raw records
// migrate onto the canonical key, and a raw save cannot bypass the
// deleted-session tombstone.
func TestGoalTodoKeyingUnified(t *testing.T) {
	dir := t.TempDir()
	goals, err := goal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	todos, err := todo.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	plan := []goal.Todo{{Content: "ship it", Status: goal.TodoPending}}
	if _, err := goals.Save(goal.SessionKey("s1"), goal.Goal{Objective: "x", Todos: plan}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"s1", goal.SessionKey("s1")} {
		items, err := todos.Load(key)
		if err != nil || len(items) != 1 || items[0].Content != "ship it" {
			t.Fatalf("todos.Load(%q) = %v, %v", key, items, err)
		}
	}
	// Toggle through the raw id, read through the canonical key.
	if err := todos.Update("s1", "ship it", goal.TodoCompleted); err != nil {
		t.Fatal(err)
	}
	items, _ := todos.Load(goal.SessionKey("s1"))
	if len(items) != 1 || items[0].Status != goal.TodoCompleted {
		t.Fatalf("toggle via raw id not visible canonically: %v", items)
	}

	// Legacy raw-key record migrates on read.
	legacy := []byte(`{"objective":"legacy","status":"active","todos":[{"content":"old plan","status":"pending"}]}`)
	if err := os.WriteFile(filepath.Join(dir, "s2.goal.json"), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	got, exists, err := goals.Load(goal.SessionKey("s2"))
	if err != nil || !exists || got.Objective != "legacy" {
		t.Fatalf("legacy load = %+v %v %v", got, exists, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "s2.goal.json")); !os.IsNotExist(err) {
		t.Fatalf("legacy raw record not retired after migration: %v", err)
	}
	items, _ = todos.Load("s2")
	if len(items) != 1 || items[0].Content != "old plan" {
		t.Fatalf("migrated plan not visible: %v", items)
	}

	// Tombstone binds raw saves too.
	if err := sessiontombstone.Mark(sessiontombstone.Path(filepath.Join(dir, ".state")), "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := goals.Save("gone", goal.Goal{Objective: "x"}); err == nil {
		t.Fatal("raw save bypassed the deleted-session tombstone")
	}
}
