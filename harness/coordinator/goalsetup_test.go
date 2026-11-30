package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ceraa/harness/goal"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// goalSetupSeamRun drives a whole run against a fake provider that issues the
// given calls in order and then answers, and returns the tool results the model
// actually read plus the persisted session.
//
// It follows goalCloseSeamRun: the reminder is one more term in the sum at
// runner.go, so the assertion has to be about the bytes on the wire and the
// message the session keeps, not about the function that rendered it.
func goalSetupSeamRun(t *testing.T, sessionID string, calls []scriptedCall, goalDirs ...string) ([]string, *sessionstore.Session) {
	t.Helper()
	work := t.TempDir()
	goalDir := ""
	if len(goalDirs) > 0 {
		goalDir = goalDirs[0]
	}

	var (
		mu         sync.Mutex
		toolResult []string
		requests   atomic.Int32
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, m := range body.Messages {
			if m.Role == "tool" {
				toolResult = append(toolResult, m.Content)
			}
		}
		mu.Unlock()

		var payload map[string]any
		i := int(requests.Add(1)) - 1
		if i < len(calls) {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index":    0,
					"id":       fmt.Sprintf("call%d", i+1),
					"function": map[string]any{"name": calls[i].name, "arguments": calls[i].args},
				}},
			}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	if goalDir == "" {
		goalDir = t.TempDir()
	}
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := RunnerConfig{
		SessionID:       sessionID,
		SystemPrompt:    "STATIC",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         work,
		GoalDir:         goalDir,
		// A goal created by one of these calls would be continued by the runner,
		// and a continued run never reaches the final answer these cases are
		// about. Goal continuation is covered by its own tests.
		StopWhenIdle: true,
		MaxRequests:  len(calls) + 2,
	}
	runner := New(config, store, tool.DefaultRegistry())
	if _, err := runner.Run(context.Background(), "do the task"); err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), toolResult...), sess
}

// bashCalls is n identical trivial shell calls, spelled once so a case reads as
// its tool-call count rather than as a wall of JSON.
func bashCalls(n int) []scriptedCall {
	out := make([]scriptedCall, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, scriptedCall{name: "bash", args: `{"command":"true"}`})
	}
	return out
}

func toolMessageByCall(sess *sessionstore.Session, id string) *sessionstore.Message {
	for i := range sess.Messages {
		if sess.Messages[i].Role == llm.RoleTool && sess.Messages[i].ToolCallID == id {
			return &sess.Messages[i]
		}
	}
	return nil
}

// The seam: the sixth completed call is the one that carries the reminder, so
// the model reads it in the turn the work is still in hand. Five calls is not
// yet evidence of a multi-step task, and the seventh must not repeat the ask.
func TestTheSixthToolCallAsksForAGoal(t *testing.T) {
	results, sess := goalSetupSeamRun(t, "goal-setup", bashCalls(goalSetupAfter))

	carrying := 0
	for _, text := range results {
		if !strings.Contains(text, "<goal_reminder>") {
			continue
		}
		carrying++
		for _, want := range []string{"create_goal", "update_goal", "todos", "survives this run"} {
			if !strings.Contains(text, want) {
				t.Errorf("the reminder is missing %q: %q", want, text)
			}
		}
		// The tool's own answer has to survive: a reminder that replaces the
		// result hides what the command actually did.
		if !strings.Contains(text, "Full output") && strings.TrimSpace(text) == "" {
			t.Errorf("the reminder replaced the tool result: %q", text)
		}
	}
	if carrying == 0 {
		t.Fatalf("no tool result the model reads carries the reminder: %#v", results)
	}

	sixth := toolMessageByCall(sess, fmt.Sprintf("call%d", goalSetupAfter))
	if sixth == nil {
		t.Fatalf("the sixth call left no tool message")
	}
	if !strings.Contains(sixth.ToolResult, "<goal_reminder>") {
		t.Errorf("the sixth call's result does not carry the reminder: %q", sixth.ToolResult)
	}
	for i := 1; i < goalSetupAfter; i++ {
		message := toolMessageByCall(sess, fmt.Sprintf("call%d", i))
		if message == nil {
			t.Fatalf("call %d left no tool message", i)
		}
		if strings.Contains(message.ToolResult, "<goal_reminder>") {
			t.Errorf("call %d fired the reminder before the line: %q", i, message.ToolResult)
		}
	}
}

func TestTheGoalReminderWaitsForTheSixthCall(t *testing.T) {
	_, sess := goalSetupSeamRun(t, "goal-setup-early", bashCalls(goalSetupAfter-1))
	for _, message := range sess.Messages {
		if message.Role == llm.RoleTool && strings.Contains(message.ToolResult, "<goal_reminder>") {
			t.Errorf("the reminder fired at %d calls: %q", goalSetupAfter-1, message.ToolResult)
		}
	}
}

// A goal that already exists must not be overwritten by a reminder written for
// a task that has none. Active is the common case in a continuation; a paused
// or blocked goal gets its own variant (covered below), so this seam keeps to
// the states that stay quiet.
func TestTheGoalReminderStaysQuietWhenAGoalAlreadyExists(t *testing.T) {
	cases := []struct {
		name  string
		calls []scriptedCall
	}{
		{
			name:  "active goal",
			calls: append([]scriptedCall{createGoalCall}, bashCalls(goalSetupAfter-1)...),
		},
		{
			name:  "goal created as the sixth call",
			calls: append(bashCalls(goalSetupAfter-1), createGoalCall),
		},
		{
			name:  "goal closed as the sixth call",
			calls: append(append([]scriptedCall{createGoalCall}, bashCalls(goalSetupAfter-2)...), closeGoalCall),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sess := goalSetupSeamRun(t, "goal-setup-quiet", tc.calls)
			for _, message := range sess.Messages {
				if message.Role == llm.RoleTool && strings.Contains(message.ToolResult, "<goal_reminder>") {
					t.Errorf("the reminder fired with an existing goal: %q", message.ToolResult)
				}
			}
		})
	}
}

// The other half of the seam, same rule as goalCloseNote: the operation record
// keeps what the tool returned, so a later reader is not told which harness
// reminders happened to fire at the time.
func TestTheGoalReminderNeverReachesTheOperationRecord(t *testing.T) {
	_, sess := goalSetupSeamRun(t, "goal-setup-split", bashCalls(goalSetupAfter))

	reminders := 0
	for _, message := range sess.Messages {
		if message.Role == llm.RoleTool && strings.Contains(message.ToolResult, "<goal_reminder>") {
			reminders++
		}
	}
	if reminders != 1 {
		t.Fatalf("want exactly one reminder on the model path, got %d", reminders)
	}
	for _, op := range sess.Operations {
		if strings.Contains(op.Output, "<goal_reminder>") {
			t.Errorf("the reminder leaked into the stored operation record: %q", op.Output)
		}
	}
}

// A paused or blocked goal still stands, so the reminder fires with a variant
// that names the record and leaves the relatedness call to the model.
func TestTheGoalReminderNamesAPausedOrBlockedGoal(t *testing.T) {
	for _, status := range []string{"paused", "blocked"} {
		t.Run(status, func(t *testing.T) {
			statusCall := scriptedCall{name: "update_goal", args: fmt.Sprintf(`{"status":%q,"reason":"owner asked"}`, status)}
			calls := append([]scriptedCall{createGoalCall, statusCall}, bashCalls(goalSetupAfter-2)...)
			goalDir := t.TempDir()
			results, _ := goalSetupSeamRun(t, "goal-setup-live-"+status, calls, goalDir)
			probe, err := goal.New(goalDir)
			if err != nil {
				t.Fatal(err)
			}
			written, ok, loadErr := probe.Load(goal.SessionKey("goal-setup-live-" + status))
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if !ok || written.Status != goal.Status(status) {
				t.Fatalf("the run left the goal %v (want %s)", written.Status, status)
			}

			carrying := 0
			for _, text := range results {
				if !strings.Contains(text, "<goal_reminder>") {
					continue
				}
				carrying++
				t.Logf("carrying result (%d chars)", len(text))
				for _, want := range []string{status, "relates", "get_goal", "create_goal"} {
					if !strings.Contains(text, want) {
						t.Errorf("the reminder is missing %q: %q", want, text)
					}
				}
			}
			if carrying == 0 {
				t.Fatalf("the reminder never fired on a %s goal", status)
			}
		})
	}
}

// Read-only discovery and a failed call do not advance the goal reminder: an
// exploratory turn spent reading and missing must not be pushed into the
// create_goal ceremony, so the reminder keys on the sixth counted call, a
// completed mutating one.
func TestReadOnlyDiscoveryAndFailuresDoNotCountTowardTheGoalReminder(t *testing.T) {
	calls := []scriptedCall{
		{name: "bash", args: `{"command":"printf hi > note.txt"}`},
		{name: "read", args: `{"path":"note.txt"}`},
		{name: "bash", args: `{"command":"false"}`},
	}
	calls = append(calls, bashCalls(goalSetupAfter-1)...)
	_, sess := goalSetupSeamRun(t, "goal-setup-readonly", calls)

	// The read returned the file, so its exclusion is the read-only rule at
	// work, not the failure rule. Assertions go by call id, not wire order:
	// results arrive out of order on the wire.
	if got := toolMessageByCall(sess, "call2"); got == nil || !strings.Contains(got.ToolResult, "hi") {
		t.Fatalf("the read did not return the file it was pointed at: %v", got)
	}
	for i := 1; i <= 7; i++ {
		if got := toolMessageByCall(sess, fmt.Sprintf("call%d", i)); got != nil && strings.Contains(got.ToolResult, "<goal_reminder>") {
			t.Errorf("the reminder fired at call %d, before the sixth counted call: %q", i, got.ToolResult)
		}
	}
}
