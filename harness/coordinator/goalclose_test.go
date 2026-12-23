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
	"time"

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
	// The session store is the process-wide faze database, keyed by session
	// id, and it outlives one test binary. A fixed id would make this run
	// resume the transcript of an earlier one - the previous subtest's tool
	// messages would then ride in this run's request history and every
	// assertion about "what this run emitted" would read them.
	sessionID = fmt.Sprintf("%s-%d", sessionID, time.Now().UnixNano())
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

// The seam: closing a goal has to reach the model with the reminder attached to
// the very result that closed it, so it is read while the findings are still in
// context and before the answer that ends the run. The reminder names the notes
// path and never asks for a note in the workspace.
func TestClosingAGoalAsCompletedNudgesTheModelToRecordFindings(t *testing.T) {
	notesDir := t.TempDir()
	results, sess, _ := goalCloseSeamRun(t, "goal-close", notesDir, []scriptedCall{createGoalCall, lockGoalCall})
	carrying := 0
	for _, text := range results {
		if !strings.Contains(text, "<goal_complete>") {
			continue
		}
		carrying++
		for _, want := range []string{"Goal closed as completed", notesDir, "Never write notes into the workspace", "concise"} {
			if !strings.Contains(text, want) {
				t.Errorf("the nudge is missing %q: %q", want, text)
			}
		}
		// A short run gets the findings request only: the script note is
		// reserved for runs long enough to be worth replaying.
		if strings.Contains(text, "one-tap") {
			t.Errorf("the script note fired on a short run: %q", text)
		}
		// The tool's own answer has to survive: a reminder that replaces the
		// result hides the goal record the model just wrote.
		if !strings.Contains(text, `"status":"completed"`) {
			t.Errorf("the nudge replaced the tool result rather than accompanying it: %q", text)
		}
	}
	if carrying == 0 {
		t.Fatalf("no tool result the model reads carries the nudge: %#v", results)
	}
	// The other half of the same seam: the session record keeps what the tool
	// returned, so a later reader is not told which reminders fired at the time.
	for _, op := range sess.Operations {
		if strings.Contains(op.Output, "<goal_complete>") {
			t.Errorf("the nudge leaked into the stored operation record: %q", op.Output)
		}
	}
}

// The script request is the one part of the nudge that depends on run length:
// below the threshold the note stays findings-only, at or past it the note asks
// for the process to be saved and its guidance documented in the notes path.
func TestGoalCloseNudgeAsksForAScriptOnlyAfterALongRun(t *testing.T) {
	short := goalCloseNudge("/notes", goalCloseTurnsBeforeScripting-1)
	if strings.Contains(short, "one-tap") {
		t.Errorf("below the threshold the note already asks for a script: %q", short)
	}
	long := goalCloseNudge("/notes", goalCloseTurnsBeforeScripting)
	for _, want := range []string{
		"one-tap", "plug-and-play", "multiple code changes",
		"save future sessions time", "document the guidance in the notes path", "15 turns",
	} {
		if !strings.Contains(long, want) {
			t.Errorf("the long-run note is missing %q: %q", want, long)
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
		nudge bool
	}{
		{"create only", []scriptedCall{createGoalCall}, false},
		{"plan-only update", []scriptedCall{createGoalCall, planOnlyCall}, false},
		{"paused instead of completed", []scriptedCall{createGoalCall, pauseGoalCall}, false},
		// A completed close always nudges; with nothing settled it still
		// writes no note file.
		{"trivial completed without decisions or invariants", []scriptedCall{createGoalCall, closeGoalCall}, true},
		{"failed close", []scriptedCall{closeGoalCall}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notesDir := t.TempDir()
			results, _, _ := goalCloseSeamRun(t, "goal-close-silent", notesDir, tc.calls)
			if len(results) == 0 {
				t.Fatal("no tool result reached the model")
			}
			for _, text := range results {
				if !tc.nudge && strings.Contains(text, "<goal_complete>") {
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
	stamp := time.Now().UnixNano()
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
		SessionID:       fmt.Sprintf("note-loop-1-%d", stamp),
		Scope:           "owner",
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
			if m.Role == "user" && strings.Contains(m.Content, "<related-memory>") {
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
		SessionID:       fmt.Sprintf("note-loop-2-%d", stamp),
		Scope:           "owner",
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
	// The header wording depends on what else matched: notes alone say
	// "use read to see full details:", while a session or claim match
	// alongside the note switches to "read for notes:". Either proves
	// the note pointer is there; pinning one wording made this test
	// fail in the full suite, where the earlier session also matches.
	notePointer := strings.Contains(gotUser, "Relevant memory selected for this message") ||
		strings.Contains(gotUser, "read for notes:")
	if !notePointer || !strings.Contains(gotUser, "- note ") {
		t.Fatalf("expected note pointer in <related-memory>: %q", gotUser)
	}
	if !strings.Contains(gotUser, "bun install") {
		t.Fatalf("expected matched note topic in <related-memory>: %q", gotUser)
	}
}
