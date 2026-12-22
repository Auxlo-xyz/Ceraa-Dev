package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// Corrective prepare errors repair inside the run. Two different
// zero-progress errors in a row, and the same error repeated on turns
// that also dispatched real work, must never disable tools and stop
// the run. Only the same error repeating with zero progress forces a
// final answer.
func TestCorrectiveErrorsOnlyForceFinalOnSameZeroProgressRepeat(t *testing.T) {
	run := func(t *testing.T, turns [][]map[string]any) (int32, bool, string) {
		t.Helper()
		var requests atomic.Int32
		var toolsDisabled atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["tool_choice"] == "none" {
				toolsDisabled.Store(true)
			}
			n := int(requests.Add(1))
			var payload map[string]any
			if n <= len(turns) {
				calls := make([]any, 0, len(turns[n-1]))
				for i, call := range turns[n-1] {
					calls = append(calls, map[string]any{
						"index": i,
						"id":    fmt.Sprintf("call-%d-%d", n, i),
						"function": map[string]any{
							"name":      call["name"],
							"arguments": call["arguments"],
						},
					})
				}
				payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": calls}}}}
			} else {
				payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}}
			}
			encoded, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer server.Close()
		store, err := sessionstore.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		res, err := New(RunnerConfig{
			SessionID:       "corrective-guard",
			SystemPrompt:    "test",
			Model:           llm.FromProvider(server.URL, "test", "test"),
			ModelCatalogURL: "http://127.0.0.1:1",
			WorkDir:         t.TempDir(),
			GoalDir:         t.TempDir(),
		}, store, tool.DefaultRegistry()).Run(context.Background(), "go")
		if err != nil {
			t.Fatal(err)
		}
		return requests.Load(), toolsDisabled.Load(), res.Final
	}

	unknown := map[string]any{"name": "no_such_tool", "arguments": `{}`}
	badJSON := map[string]any{"name": "bash", "arguments": `{`}
	valid := map[string]any{"name": "bash", "arguments": `{"command":"true"}`}

	t.Run("different errors with zero progress", func(t *testing.T) {
		requests, disabled, final := run(t, [][]map[string]any{
			{unknown},
			{badJSON},
			{unknown},
			{valid},
		})
		if disabled {
			t.Fatal("different corrective errors disabled tools")
		}
		if requests != 5 || final != "done" {
			t.Fatalf("requests=%d final=%q, want 5 and done", requests, final)
		}
	})

	t.Run("same error with progress each turn", func(t *testing.T) {
		requests, disabled, final := run(t, [][]map[string]any{
			{badJSON, valid},
			{badJSON, valid},
			{valid},
		})
		if disabled {
			t.Fatal("corrective error beside dispatched work disabled tools")
		}
		if requests != 4 || final != "done" {
			t.Fatalf("requests=%d final=%q, want 4 and done", requests, final)
		}
	})
}
