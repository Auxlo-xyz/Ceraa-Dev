package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// scriptedCall is one tool call the fake provider will emit, one per request.
type scriptedCall struct {
	name string
	args string
}

// goalCloseSeamRun drives a whole run against a fake provider that issues the
// given calls in order and then answers, and returns the tool results the model
// actually read plus the persisted session.
func goalCloseSeamRun(t *testing.T, sessionID, notesDir string, calls []scriptedCall) ([]string, *sessionstore.Session, string) {
	t.Helper()
	work := t.TempDir()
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
		GoalDir:         t.TempDir(),
		NotesDir:        notesDir,
		StopWhenIdle:    true,
		MaxRequests:     6,
	}
	runner := New(config, store, tool.DefaultRegistry())
	if _, err := runner.Run(context.Background(), "close the goal"); err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), toolResult...), sess, work
}

var (
	createGoalCall = scriptedCall{name: "create_goal", args: `{"objective":"map the goal system"}`}
	closeGoalCall  = scriptedCall{name: "update_goal", args: `{"status":"completed","reason":"mapped it"}`}
	lockGoalCall   = scriptedCall{name: "update_goal", args: `{"status":"completed","reason":"settled architecture","decisions":[{"choice":"Use SQLite for state","rejected":"flat JSON","why":"concurrent reads stay safe"}],"invariants":["Never block tool dispatch on compaction"]}`}
	planOnlyCall   = scriptedCall{name: "update_goal", args: `{"todos":[{"content":"step one","status":"completed","priority":"high"}]}`}
	pauseGoalCall  = scriptedCall{name: "update_goal", args: `{"status":"paused","reason":"waiting on the owner"}`}
)

func TestClosingAGoalAsCompletedDoesNotEmitGoalCompleteNudge(t *testing.T) {
	notesDir := t.TempDir()
	results, sess, _ := goalCloseSeamRun(t, "goal-close", notesDir, []scriptedCall{createGoalCall, lockGoalCall})
	if len(results) == 0 {
		t.Fatal("no tool result reached the model")
	}
	sawCompleted := false
	for _, text := range results {
		if strings.Contains(text, "<goal_complete>") {
			t.Fatalf("unexpected <goal_complete> nudge in tool result: %q", text)
		}
		if strings.Contains(text, `"status":"completed"`) {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatalf("closing tool result missing completed status: %#v", results)
	}
	for _, op := range sess.Operations {
		if strings.Contains(op.Output, "<goal_complete>") {
			t.Errorf("nudge leaked into operation record: %q", op.Output)
		}
	}
}

func TestClosingAGoalWithDecisionsPersistsNoteSilently(t *testing.T) {
	notesDir := t.TempDir()
	_, _, work := goalCloseSeamRun(t, "goal-close-persist", notesDir, []scriptedCall{createGoalCall, lockGoalCall})

	slug := strings.ToLower(filepath.Base(work))
	notePath := filepath.Join(notesDir, slug+".md")
	raw, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatalf("expected note file %s to be written on goal completion: %v", notePath, err)
	}
	text := string(raw)
	for _, want := range []string{
		"Use SQLite for state",
		"rejected: flat JSON",
		"concurrent reads stay safe",
		"Invariant: Never block tool dispatch on compaction",
		"map the goal system",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("persisted note missing %q:\n%s", want, text)
		}
	}
}

func TestClosingATrivialOrUnfinishedGoalWritesNoNote(t *testing.T) {
	cases := []struct {
		name  string
		calls []scriptedCall
	}{
		{"create only", []scriptedCall{createGoalCall}},
		{"plan-only update", []scriptedCall{createGoalCall, planOnlyCall}},
		{"paused instead of completed", []scriptedCall{createGoalCall, pauseGoalCall}},
		{"trivial completed without decisions or invariants", []scriptedCall{createGoalCall, closeGoalCall}},
		{"failed close", []scriptedCall{closeGoalCall}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notesDir := t.TempDir()
			results, _, _ := goalCloseSeamRun(t, "goal-close-silent", notesDir, tc.calls)
			if len(results) == 0 {
				t.Fatal("no tool result reached the model")
			}
			for _, text := range results {
				if strings.Contains(text, "<goal_complete>") {
					t.Errorf("unexpected <goal_complete> on %q: %q", tc.name, text)
				}
			}
			entries, err := os.ReadDir(notesDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("expected no notes written on %q, found %d files", tc.name, len(entries))
			}
		})
	}
}

func TestCompletedGoalNoteSurfacesInNextRunRelatedMemory(t *testing.T) {
	notesDir := t.TempDir()
	work := t.TempDir()

	// Run 1: settle a decision and close the goal.
	store1, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var req1 atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		calls := []scriptedCall{
			{name: "create_goal", args: `{"objective":"fix wrangler deploy failure"}`},
			{name: "update_goal", args: `{"status":"completed","reason":"fixed","decisions":[{"choice":"Run bun install inside subproject","rejected":"root install","why":"wrangler resolves local packages"}]}`},
		}
		i := int(req1.Add(1)) - 1
		var payload map[string]any
		if i < len(calls) {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index":    0,
					"id":       fmt.Sprintf("c%d", i+1),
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
	defer srv1.Close()

	r1 := New(RunnerConfig{
		SessionID:       "note-loop-1",
		SystemPrompt:    "STATIC",
		Model:           llm.FromProvider(srv1.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         work,
		GoalDir:         t.TempDir(),
		NotesDir:        notesDir,
		StopWhenIdle:    true,
		MaxRequests:     6,
	}, store1, tool.DefaultRegistry())
	if _, err := r1.Run(context.Background(), "deploy the worker"); err != nil {
		t.Fatal(err)
	}

	// Run 2: new session in the same project sees the persisted note in <related-memory>.
	store2, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var seenUser string
	var mu sync.Mutex
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			if m.Role == "user" {
				seenUser = m.Content
			}
		}
		mu.Unlock()
		payload := map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "ok"}}}}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv2.Close()

	r2 := New(RunnerConfig{
		SessionID:       "note-loop-2",
		SystemPrompt:    "STATIC",
		Model:           llm.FromProvider(srv2.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         work,
		GoalDir:         t.TempDir(),
		NotesDir:        notesDir,
		StopWhenIdle:    true,
		MaxRequests:     4,
	}, store2, tool.DefaultRegistry())
	if _, err := r2.Run(context.Background(), "why did wrangler deploy fail?"); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	gotUser := seenUser
	mu.Unlock()
	if !strings.Contains(gotUser, "<related-memory>") {
		t.Fatalf("expected <related-memory> block on follow-up run user message: %q", gotUser)
	}
	if !strings.Contains(gotUser, "use read to see full details:") || !strings.Contains(gotUser, "- note ") {
		t.Fatalf("expected note pointer in <related-memory>: %q", gotUser)
	}
	if !strings.Contains(gotUser, "bun install") {
		t.Fatalf("expected matched note topic in <related-memory>: %q", gotUser)
	}
}
