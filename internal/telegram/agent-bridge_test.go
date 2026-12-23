package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal/config"
)

func TestRunAgentMaintainsToolPairsAcrossLongTurns(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode provider request: %v", err)
		}
		if requests.Load() > 0 {
			assertToolPairs(t, request.Messages)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var payload map[string]any
		switch requests.Add(1) {
		case 1:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_1", "function": map[string]any{"name": "run", "arguments": `{"tool":"read","arguments":{"path":"../../go.mod"}}`}},
				map[string]any{"index": 1, "id": "call_2", "function": map[string]any{"name": "run", "arguments": `{"tool":"read","arguments":{"path":"../../prompt/system.txt"}}`}},
			}}}}}
		case 2:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_3", "function": map[string]any{"name": "run", "arguments": `{"tool":"read","arguments":{"path":"../../go.mod"}}`}},
			}}}}}
		default:
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "finished"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	dir := t.TempDir()
	cfg := &config.Config{
		LLM: config.LLMProvider{
			URL:             server.URL,
			APIKey:          "test",
			Model:           "test",
			ContextLimit:    236000,
			MaxOutputTokens: 1024,
		},
		SessionFile:    dir,
		EvaluationFile: dir + "/evaluations.json",
	}
	var final string
	err := runAgentWithConfigContextAt(context.Background(), "long-session", "work for several turns", cfg, dir, nil, nil, nil, func(answer string) { final = answer }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if final != "finished" {
		t.Fatalf("unexpected final answer: %q", final)
	}
	if requests.Load() != 3 {
		t.Fatalf("expected 3 provider requests, got %d", requests.Load())
	}

	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load("long-session")
	if err != nil {
		t.Fatal(err)
	}
	if sessionstore.Recover(sess) {
		t.Fatal("completed session still has unresolved operations")
	}
	calls := 0
	results := 0
	for _, message := range sess.Messages {
		calls += len(message.AllToolCalls())
		if message.Role == llm.RoleTool {
			results++
		}
	}
	if calls != 3 || results != 3 {
		t.Fatalf("expected 3 calls and 3 results, got %d and %d", calls, results)
	}
}

func TestTelegramProviderUsesGeminiThoughtSignatures(t *testing.T) {
	if !telegramProviderUsesGeminiThoughtSignatures("custom", config.LLMProvider{Model: "gemini-3.5-flash"}) {
		t.Fatal("expected Gemini model to enable thought signatures")
	}
	if !telegramProviderUsesGeminiThoughtSignatures("custom", config.LLMProvider{Model: "gemma-3-27b"}) {
		t.Fatal("expected Gemma model to enable thought signatures")
	}
	// The rule follows the model, not the profile slot. Keying it on the
	// provider id disabled the signature round-trip for an env-configured
	// Gemini model, and every turn after the first tool call failed with a 400.
	for _, providerID := range []string{"default", "", "custom", "openrouter"} {
		if !telegramProviderUsesGeminiThoughtSignatures(providerID, config.LLMProvider{Model: "gemini-3.5-flash"}) {
			t.Fatalf("provider %q must still enable thought signatures for a Gemini model", providerID)
		}
	}
	// A Gemini model reached through a renamed proxy is still detected by host.
	if !telegramProviderUsesGeminiThoughtSignatures("default", config.LLMProvider{
		Model: "internal-coding-model",
		URL:   "https://generativelanguage.googleapis.com/v1beta/openai",
	}) {
		t.Fatal("a Gemini host must enable thought signatures regardless of model name")
	}
	if telegramProviderUsesGeminiThoughtSignatures("custom", config.LLMProvider{Model: "gpt-5"}) {
		t.Fatal("non-Gemini model must not enable thought signatures")
	}
}

// TestNeedsPermissionProtectsDestructiveBashButAllowsSystemReads pins the
// gate Telegram wires into its runner: the shared table in harness/tool, so
// this surface cannot drift from the TUI again. The table itself is covered
// case by case in harness/tool/permission_test.go.
func TestNeedsPermissionProtectsDestructiveBashButAllowsSystemReads(t *testing.T) {
	if !tool.NeedsPermission("bash", map[string]any{"command": "rm -rf /tmp/example"}) {
		t.Fatal("destructive bash command should require approval")
	}
	if tool.NeedsPermission("bash", map[string]any{"command": "cat /etc/hosts"}) {
		t.Fatal("system read should not require approval")
	}
	if !tool.NeedsPermission("run_command_with_secret", map[string]any{"command": "curl https://example.com"}) {
		t.Fatal("secret-bearing network command should require approval on Telegram")
	}
	if !tool.NeedsPermission("bash", map[string]any{"command": "rm /tmp/example"}) {
		t.Fatal("bash rm should require approval")
	}
}

func assertToolPairs(t *testing.T, messages []map[string]any) {
	t.Helper()
	pending := make(map[string]bool)
	for _, message := range messages {
		role, _ := message["role"].(string)
		if role == "assistant" {
			calls, _ := message["tool_calls"].([]any)
			for _, raw := range calls {
				call, _ := raw.(map[string]any)
				id, _ := call["id"].(string)
				pending[id] = true
			}
		}
		if role != "tool" {
			continue
		}
		id, _ := message["tool_call_id"].(string)
		if !pending[id] {
			t.Errorf("tool result %q has no preceding assistant call", id)
		}
		delete(pending, id)
	}
	if len(pending) != 0 {
		t.Errorf("provider request contains unresolved tool calls: %v", pending)
	}
}

func TestRunAgentHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runAgentContext(ctx, "cancelled", "task", nil, nil, nil, nil, nil, nil); err == nil {
		t.Fatal("expected cancellation error")
	}
}
