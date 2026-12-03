package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// runEmptyFinal drives a run whose provider answers every request with neither
// content nor tool calls: the empty final the runner's last-content handling
// exists for. The returned count is the run's real request spend.
func runEmptyFinal(t *testing.T, sessionID string, seed *goal.Goal) (int, string) {
	t.Helper()
	goalDir := t.TempDir()
	if seed != nil {
		gs, err := goal.New(goalDir)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		seed.CreatedAt, seed.UpdatedAt = now, now
		if _, err := gs.Save(goal.SessionKey(sessionID), *seed); err != nil {
			t.Fatal(err)
		}
	}
	var reqCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{}}},
			"usage":   map[string]any{"prompt_tokens": 60, "completion_tokens": 0, "total_tokens": 60},
		})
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
		SystemPrompt:    "test",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		WorkDir:         t.TempDir(),
		GoalDir:         goalDir,
	}
	result, err := New(config, store, tool.DefaultRegistry()).Run(context.Background(), "go")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return reqCount, result.Final
}

// In a goal run an empty final is a dropped step, not an answer: the runner
// purely retries with tools live instead of forcing a text-only report that
// ends the run and stalls the goal. The forced-final path is the bounded
// leftover: three pure retries, then the answer-only retry it always had.
func TestGoalRunPurelyRetriesAnEmptyFinal(t *testing.T) {
	count, final := runEmptyFinal(t, "goal-empty", &goal.Goal{
		Objective: "keep working",
		Status:    goal.StatusActive,
	})
	if count != 5 {
		t.Errorf("requests = %d, want 5 (initial, three pure retries, one forced final)", count)
	}
	if final != "The model completed without producing a final response." {
		t.Errorf("final = %q, want the honest fallback", final)
	}
}

// No goal, the old behavior stands: one answer-only retry, then the fallback.
// The retry stays cheap where nothing is running unattended.
func TestNonGoalRunStillForcesAFinalAfterOneEmptyAnswer(t *testing.T) {
	count, final := runEmptyFinal(t, "plain-empty", nil)
	if count != 2 {
		t.Errorf("requests = %d, want 2 (initial, one answer-only retry)", count)
	}
	if final != "The model completed without producing a final response." {
		t.Errorf("final = %q, want the honest fallback", final)
	}
}
