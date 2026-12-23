package tool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/goal"
	"ceraa/harness/operation"
)

func gateTestGoal(t *testing.T) (string, func(extra map[string]any) (goal.Goal, string, error)) {
	t.Helper()
	dir := t.TempDir()
	args := func(extra map[string]any) map[string]any {
		base := map[string]any{"goal_dir": dir, "session_id": "s"}
		for key, value := range extra {
			base[key] = value
		}
		return base
	}
	if _, err := runGoal(operation.Spec{Type: "create_goal", Args: args(map[string]any{"objective": "ship it"})}); err != nil {
		t.Fatal(err)
	}
	// The result is plain lines now, with any caller-facing note first.
	// The stored record is the authority for the goal itself.
	update := func(extra map[string]any) (goal.Goal, string, error) {
		reply, err := runGoal(operation.Spec{Type: "update_goal", Args: args(extra)})
		if err != nil {
			return goal.Goal{}, "", err
		}
		note := ""
		if before, _, ok := strings.Cut(reply, "\nGoal: "); ok && !strings.HasPrefix(reply, "Goal: ") {
			note = before
		}
		store, err := goal.New(dir)
		if err != nil {
			return goal.Goal{}, "", err
		}
		got, _, err := store.Load(goal.SessionKey("s"))
		return got, note, err
	}
	return dir, update
}

// A completed status folds plan items the final call leaves open and names
// the fold in the result, so the model's explicit completion is not refused
// over bookkeeping; a call that closes its own todos while declaring
// completion is judged on the merged record as before.
func TestCompletionGateFoldsOpenTodos(t *testing.T) {
	_, update := gateTestGoal(t)
	if _, _, err := update(map[string]any{"todos": []map[string]any{
		{"content": "wire the gate", "status": goal.TodoPending, "priority": "high"},
	}}); err != nil {
		t.Fatal(err)
	}
	got, note, err := update(map[string]any{"status": "completed"})
	if err != nil {
		t.Fatalf("completion with an open todo was refused: %v", err)
	}
	if got.Status != goal.StatusCompleted {
		t.Fatalf("status reads %q, want completed", got.Status)
	}
	if len(got.Todos) != 1 || got.Todos[0].Status != goal.TodoCompleted {
		t.Fatalf("open todo was not folded: %+v", got.Todos)
	}
	if !strings.Contains(note, "wire the gate") {
		t.Fatalf("fold note does not name the folded todo: %q", note)
	}
	// A close-out that already marks the todo done carries no fold note.
	got, note, err = update(map[string]any{"status": "active", "todos": []map[string]any{
		{"content": "wire the gate", "status": goal.TodoCompleted, "priority": "high"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = update(map[string]any{"status": "completed"}); err != nil {
		t.Fatal(err)
	}
	if note != "" {
		t.Fatalf("a completed todo fold produced a note: %q", note)
	}
	_ = got
}

// With a verification command configured, a completion that is dirty (edited
// past the last verified pass) runs the command: a failing command refuses
// the completion with its output, a passing one completes and stamps, and the
// next completion with no edits since skips the rerun.
func TestCompletionGateRunsVerificationWhenDirty(t *testing.T) {
	dir, update := gateTestGoal(t)
	// The journal lives in the session dir and the edited file in the
	// workspace: captures of credential/session material are refused,
	// so one directory cannot play both roles.
	sessionDir := t.TempDir()
	t.Setenv("CERAA_VERIFY_COMMAND", "sh -c 'echo build broken >&2; exit 3'")
	t.Setenv("CERAA_SESSION_FILE", sessionDir)
	t.Setenv("CERAA_WORKSPACE_ROOT", dir)
	if err := operation.MarkWorkspaceVerified(); err != nil {
		t.Fatal(err)
	}
	// Dirty the workspace past the stamp with a real journaled capture.
	dirty := filepath.Join(dir, "work.txt")
	if err := os.WriteFile(dirty, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	operation.CaptureForTest(dirty)
	if err := os.WriteFile(dirty, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := update(map[string]any{"status": "completed"})
	if err == nil || !strings.Contains(err.Error(), "the check failed") {
		t.Fatalf("dirty completion with a failing verify was not refused: %v", err)
	}
	if !strings.Contains(err.Error(), "build broken") {
		t.Fatalf("refusal does not carry the command output: %v", err)
	}
	// Fix the command; the gate reruns it, the pass stamps, completion lands.
	t.Setenv("CERAA_VERIFY_COMMAND", "true")
	if _, _, err := update(map[string]any{"status": "completed"}); err != nil {
		t.Fatalf("clean verify did not complete the goal: %v", err)
	}
	// A second completion with no edits since the stamp does not rerun.
	t.Setenv("CERAA_VERIFY_COMMAND", "sh -c 'echo must not run >&2; exit 3'")
	if _, _, err := update(map[string]any{"status": "completed"}); err != nil {
		t.Fatalf("clean state reran verification: %v", err)
	}
}

// No configured verification command means only the todos gate applies.
func TestCompletionGateSkipsVerifyWithoutCommand(t *testing.T) {
	dir, update := gateTestGoal(t)
	t.Setenv("CERAA_VERIFY_COMMAND", "")
	t.Setenv("CERAA_SESSION_FILE", dir)
	if _, _, err := update(map[string]any{"status": "completed"}); err != nil {
		t.Fatalf("completion refused without a verify command: %v", err)
	}
}

// Translate widens the operation timeout when a completion will verify, so
// the gate is not reaped at the default wire timeout underneath itself.
func TestCompletionTranslateCarriesTimeout(t *testing.T) {
	t.Setenv("CERAA_VERIFY_COMMAND", "true")
	spec, err := (&GoalTool{}).Translate(map[string]any{"status": "completed"})
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.Args["timeout"]; got != verifySpecTimeout {
		t.Fatalf("translate timeout = %v, want %v", got, verifySpecTimeout)
	}
	t.Setenv("CERAA_VERIFY_COMMAND", "")
	spec, err = (&GoalTool{}).Translate(map[string]any{"status": "completed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec.Args["timeout"]; ok {
		t.Fatal("translate set a timeout with no verify command configured")
	}
}
