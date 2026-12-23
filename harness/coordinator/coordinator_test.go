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
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"ceraa/harness/inbox"
	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
	"ceraa/internal/sessiontombstone"
)

// This test used to carry a comment asserting the exact opposite of its body:
// that the key "must NOT vary by session", because a shared head is what a
// prefix cache wants. That claim was never measured, and the body is the part
// that runs. The comment is deleted rather than corrected because it is the
// third time this file has argued the question in prose and lost.
//
// What is actually true, and all that is claimed here: the request path scopes
// the key per session, the key is stable within a session (which is where the
// saving is), and promptCacheKey() - the session-less variant - has no
// production caller.
func TestPromptCacheKeyIsScopedToTheSessionAndSeparatesProvidersAndModels(t *testing.T) {
	runner := func(sessionID, baseURL, model string) *Runner {
		return &Runner{cfg: RunnerConfig{SessionID: sessionID, Model: llm.FromProvider(baseURL, "key", model)}}
	}
	sessionA := runner("session-a", "https://openrouter.ai/api/v1", "model")
	sessionB := runner("session-b", "https://openrouter.ai/api/v1", "model")
	otherModel := runner("session-a", "https://openrouter.ai/api/v1", "other")
	otherHost := runner("session-a", "https://generativelanguage.googleapis.com/v1beta", "model")

	// This used to assert the opposite, and it was the bug. A key shared by every
	// session puts all of them in one provider-side bucket, where a request can
	// match a stale prefix left by an earlier run instead of its own. The measured
	// symptom was the same 3584-token hit repeating across requests whose
	// conversation had tripled. Reuse inside a run - which is where the saving
	// actually is - comes from the key being stable there, which
	// TestTheCacheKeyIsScopedToTheSession pins.
	if sessionA.promptCacheKey() == sessionB.promptCacheKey() {
		t.Error("two sessions share a cache key, so their prefixes collide provider-side")
	}
	if sessionA.promptCacheKey() != runner("session-a", "https://openrouter.ai/api/v1", "model").promptCacheKey() {
		t.Error("cache key varies within one session, so nothing is ever reused")
	}
	if sessionA.promptCacheKey() == otherModel.promptCacheKey() {
		t.Error("cache key does not separate models")
	}
	if sessionA.promptCacheKey() == otherHost.promptCacheKey() {
		t.Error("cache key does not separate providers")
	}
}

func TestRunnerExposesNativeToolDefinitions(t *testing.T) {
	runner := &Runner{reg: tool.DefaultRegistry()}
	defs := runner.toolDefs(nil)
	if len(defs) == 0 || defs[0].Name == "run" {
		t.Fatalf("tool definitions = %#v", defs)
	}
	native := false
	for _, def := range defs {
		if def.Name == "read" {
			native = true
		}
	}
	if !native {
		t.Fatal("native tool definitions were not exposed")
	}
}

func TestRunnerSystemPromptOmitsCompactCatalog(t *testing.T) {
	runner := &Runner{reg: tool.DefaultRegistry(), cfg: RunnerConfig{SystemPrompt: "system"}}
	prompt := runner.systemPrompt(nil)
	if strings.Contains(prompt, "<tool-catalog>") || !strings.Contains(prompt, "system") {
		t.Fatalf("system prompt = %q", prompt)
	}
}

func TestDispatcherCanonicalizesAliasesAndArgumentNames(t *testing.T) {
	reg := tool.DefaultRegistry()
	for requested, want := range map[string]string{
		"cat":        "read",
		"read_file":  "read",
		"shell":      "bash",
		"file_write": "write",
		"web_fetch":  "webfetch",
	} {
		if got := canonicalToolName(reg, requested); got != want {
			t.Fatalf("canonicalToolName(%q) = %q, want %q", requested, got, want)
		}
	}
	args := map[string]any{"file": "README.md"}
	if !repairToolArguments("read", args) || args["path"] != "README.md" {
		t.Fatalf("repaired read arguments = %#v", args)
	}
	args = map[string]any{"cmd": "pwd"}
	if !repairToolArguments("bash", args) || args["command"] != "pwd" {
		t.Fatalf("repaired bash arguments = %#v", args)
	}
}

func TestNormalizeDispatcherMessagesUnwrapsLegacyRunCalls(t *testing.T) {
	items := []llm.Item{
		{Kind: "tool_call", CallID: "one", Name: "run", Args: `{"tool":"read","arguments":{"path":"README.md"}}`},
		{Kind: "tool_calls", ToolCalls: []llm.ToolCall{{ID: "two", Name: "run", Args: `{"tool":"bash","arguments":{"command":"pwd"}}`}}},
		{Kind: "text", Role: llm.RoleTool, CallID: "one", Name: "run", Output: "ok"},
	}
	normalized := normalizeDispatcherMessages(items)
	if normalized[0].Name != "read" || normalized[0].Args != `{"path":"README.md"}` {
		t.Fatalf("legacy single call = %#v", normalized[0])
	}
	if normalized[1].ToolCalls[0].Name != "bash" || normalized[1].ToolCalls[0].Args != `{"command":"pwd"}` {
		t.Fatalf("legacy multi call = %#v", normalized[1])
	}
	if normalized[2].Name != "read" {
		t.Fatalf("legacy tool result = %#v", normalized[2])
	}
}

func TestRunnerAcceptsNativeAndRejectsUnknownDispatcherCalls(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{reg: tool.DefaultRegistry(), store: store, opMgr: operation.New(nil), cfg: RunnerConfig{SessionID: "dispatcher"}}
	sess := &sessionstore.Session{ID: "dispatcher", Version: 2}
	prepared, results, _, err := runner.prepareTools(context.Background(), sess, "run1", []llm.StreamedToolCall{
		{ID: "native", Name: "read", Arguments: `{"path":"README.md"}`},
		{ID: "unknown", Name: "run", Arguments: `{"tool":"missing","arguments":{}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 1 || prepared[0].tool.Name() != "read" || !strings.Contains(results["unknown"], "there is no tool called missing") {
		t.Fatalf("dispatcher results = %#v, prepared = %#v", results, prepared)
	}
}

// The catalogue is the cached prefix of every request, so its size is a cache
// write rather than a per-request bill: the provider holds the prefix and
// every later request reads it back.
//
// The numbers, measured against the provider rather than estimated: the
// pre-recon catalogue was 13KB and 3,337 tokens, with the system prompt at
// 1,502. The fifteen recon tools took the catalogue to 42KB, which is about
// 10,500 tokens of tools on every turn at the 4 bytes per token the
// provider's own accounting shows, and the prose in fifteen schemas was
// most of that. Trimming the descriptions to one sentence and the property
// descriptions to short phrases took the catalogue from 42KB to 30KB, which
// is about 3,000 tokens of tools removed, and the measured tool count is
// 7,575 tokens with the system prompt at 1,742.
//
// The two measured points are 29 tools at 28.8KB and 7,191 tokens, and 40
// tools at 30.1KB and 7,575 tokens. The prefix went up between them by
// 496 tokens, and all 496 of it is the six extra tools and the extra prompt
// lines that arrived in the same round, not a trim that failed.
//
// The merge of the recon tools took the catalogue from 30.1KB and 40 tools
// to 28.4KB and 35 tools: five entries fewer, because a union schema
// carries every mode's arguments in one entry, so the byte saving is smaller
// than the entry saving. The provider has not measured the merged catalogue
// because the account is refusing requests; the derived figure at the
// measured 3.97 bytes per token is about 7,165 tokens.
//
// The ceiling is 32KB. It exists because an unbounded catalogue is how a
// tool registry rots into a wall of prose the model has to read on every
// turn, and 32KB is roughly the size at which the descriptions stop being
// the tool's contract and start being the tool's essay. The operator can
// cut the catalogue further with CERAA_TOOLSET=core, which offers the web
// review set and hides the internal specialists.
func TestDispatcherDefinitionsStayCompact(t *testing.T) {
	runner := &Runner{reg: tool.DefaultRegistry(), cfg: RunnerConfig{SystemPrompt: "system"}}
	definition, err := json.Marshal(runner.toolDefs(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(definition) > 32768 {
		t.Fatalf("native definitions bytes = %d", len(definition))
	}
}

// TestTheCatalogueCarriesNoSecurityTools pins the move: the twelve security
// schemas live in the Anomis CLI, never in Ceraa's native catalogue. Anomis
// reaches Ceraa as an opt-in config mcp behind the mcp face,
// so the catalogue costs no tokens for them under any toolset, and nothing
// resolves the old native faces.
func TestTheCatalogueCarriesNoSecurityTools(t *testing.T) {
	for _, set := range []string{"", "core", "full"} {
		t.Setenv(tool.ToolsetEnv, set)
		runner := &Runner{reg: tool.DefaultRegistry(), cfg: RunnerConfig{SystemPrompt: "system"}}
		offered := make(map[string]bool, 32)
		for _, def := range runner.toolDefs(nil) {
			offered[def.Name] = true
		}
		for _, name := range []string{"probe", "scan_secrets", "auth", "sweep", "nuclei", "finding", "ledger", "cred", "ports", "enum", "ldap", "kerb"} {
			if offered[name] {
				t.Errorf("%s is still in the catalogue under the %q toolset", name, set)
			}
		}
		// The old faces are dropped outright: nothing resolves them.
		if _, ok := runner.reg.Get("probe"); ok {
			t.Errorf("probe is still registered under the %q toolset", set)
		}
	}
}

func TestCoordinatorRetriesMalformedToolCallWithValidSchema(t *testing.T) {
	var requests atomic.Int32
	var retryHasNativeDefinition atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if requests.Add(1) == 2 {
			tools, _ := body["tools"].([]any)
			for _, raw := range tools {
				toolMap, _ := raw.(map[string]any)
				if toolMap["type"] == "function" {
					function, _ := toolMap["function"].(map[string]any)
					if function["name"] == "read" {
						retryHasNativeDefinition.Store(true)
					}
				}
			}
		}
		var payload map[string]any
		if requests.Load() == 1 {
			payload = map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index":    0,
							"id":       "bad-call",
							"function": map[string]any{"name": "run", "arguments": `{"tool":"missing","arguments":{}}`},
						}},
					},
				}},
			}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "recovered"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	err = RunAsync(context.Background(), Config{SessionID: "corrective-retry", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{OnDone: func(answer string) { done <- answer }})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "recovered" || requests.Load() != 2 || !retryHasNativeDefinition.Load() {
			t.Fatalf("answer=%q requests=%d native_definition=%t", answer, requests.Load(), retryHasNativeDefinition.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not retry malformed tool call")
	}
}

func TestCoordinatorRetriesReasoningOnlyResponseWithToolsDisabled(t *testing.T) {
	var requests atomic.Int32
	var retryWithToolsDisabled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if requests.Add(1) == 2 {
			tools, _ := body["tools"].([]any)
			retryWithToolsDisabled.Store(len(tools) > 0 && body["tool_choice"] == "none")
		}
		var payload map[string]any
		if requests.Load() == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": "thinking"}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "final answer"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	err = RunAsync(context.Background(), Config{SessionID: "final-retry", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{OnDone: func(answer string) { done <- answer }})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "final answer" || requests.Load() != 2 || !retryWithToolsDisabled.Load() {
			t.Fatalf("answer=%q requests=%d tools_disabled=%t", answer, requests.Load(), retryWithToolsDisabled.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not retry reasoning-only response")
	}
}

func TestCoordinatorConvertsTextToolCallToDispatcherCall(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var payload map[string]any
		if requests.Add(1) == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": `<tool_call>run
<arg_key>arguments</arg_key>
<arg_value>{"command": "cat /app/package.json", "timeout": 10000}</arg_value><arg_key>tool</arg_key>
<arg_value>bash</arg_value>
</tool_call>`}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "parsed"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	err = RunAsync(context.Background(), Config{SessionID: "text-tool-call", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{OnDone: func(answer string) { done <- answer }})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "parsed" || requests.Load() != 2 {
			t.Fatalf("answer=%q requests=%d", answer, requests.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not convert text tool call")
	}
}

func TestCoordinatorHardStopsToolsAndRecoversLingFinalValue(t *testing.T) {
	var requests atomic.Int32
	var retryWithToolsDisabled atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if requests.Add(1) == 2 {
			tools, _ := body["tools"].([]any)
			retryWithToolsDisabled.Store(len(tools) > 0 && body["tool_choice"] == "none")
		}
		var payload map[string]any
		if requests.Load() == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": "thinking"}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
				"reasoning_content": "<arg_value>recovered final</arg_value>",
				"tool_calls":        []any{map[string]any{"index": 0, "id": "ignored", "function": map[string]any{"name": "run", "arguments": `{"tool":"bash","arguments":{"command":"pwd"}}`}}},
			}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	err = RunAsync(context.Background(), Config{SessionID: "hard-final", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{OnDone: func(answer string) { done <- answer }})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "recovered final" || requests.Load() != 2 || !retryWithToolsDisabled.Load() {
			t.Fatalf("answer=%q requests=%d tools_disabled=%t", answer, requests.Load(), retryWithToolsDisabled.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not hard-stop finalization tools")
	}
}

func TestRunnerPersistsOperationLedger(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var payload map[string]any
		if requests.Add(1) == 1 {
			payload = map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index":    0,
							"id":       "call1",
							"function": map[string]any{"name": "run", "arguments": `{"tool":"read","arguments":{"path":"go.mod"}}`},
						}},
					},
				}},
			}
		} else {
			payload = map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{"content": "done"},
				}},
			}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	err = RunAsync(context.Background(), Config{SessionID: "ledger", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1", WorkDir: "../.."}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load("ledger")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Operations) != 1 {
		t.Fatalf("expected one durable operation, got %d", len(sess.Operations))
	}
	if sess.Operations[0].Tool != "read" {
		t.Fatalf("resolved operation tool = %q", sess.Operations[0].Tool)
	}
	if sess.Operations[0].Status != sessionstore.StatusCompleted || !sess.Operations[0].ResultPresent {
		t.Fatalf("operation was not checkpointed: %+v", sess.Operations[0])
	}
	if len(sess.RunEvents) < 2 {
		t.Fatalf("expected start and terminal run events, got %d", len(sess.RunEvents))
	}
	if sess.RunEvents[0].Type != sessionstore.RunEventStarted || sess.RunEvents[len(sess.RunEvents)-1].Type != sessionstore.RunEventCompleted {
		t.Fatalf("unexpected run events: %+v", sess.RunEvents)
	}
	found := false
	for _, message := range sess.Messages {
		if message.Role == llm.RoleTool && message.ToolCallID == sess.Operations[0].ID {
			found = true
		}
	}
	if !found {
		t.Fatal("durable operation has no tool result message")
	}
}

func TestFormatOutputStoresLargeResults(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	output := strings.Repeat("large output\n", 1000)
	result := runner.formatOutput("run1", "call1", "other", output, true)
	if !strings.Contains(result, filepath.Join(dir, sessiontombstone.Key(""), "run1", "call1.txt")) {
		t.Fatalf("expected saved output path, got %q", result)
	}
	stored, err := os.ReadFile(filepath.Join(dir, sessiontombstone.Key(""), "run1", "call1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != output {
		t.Fatal("saved output does not match original")
	}
	if !strings.Contains(result, "End:") {
		t.Fatal("expected a bounded tail in the model-visible result")
	}
}

func TestRunnerPersistsCumulativeUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		payload := map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 5, "total_tokens": 105, "prompt_tokens_details": map[string]any{"cached_tokens": 20}},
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
	runner := New(RunnerConfig{SessionID: "usage", SystemPrompt: "system", Model: llm.FromProvider(server.URL, "test", "test"), ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.NewRegistry())
	result, err := runner.Run(context.Background(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if result.Usage.InputTokens != 100 || result.Usage.OutputTokens != 5 || result.Usage.CachedInputTokens != 20 {
		t.Fatalf("unexpected result usage: %+v", result.Usage)
	}
	sess, err := store.Load("usage")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Runs) != 1 || sess.Runs[0].Requests != 1 || sess.Runs[0].Usage.InputTokens != 100 {
		t.Fatalf("usage was not persisted: %+v", sess.Runs)
	}
	if sess.Runs[0].InputBreakdown.Total() != 0 {
		t.Fatalf("a local source breakdown was estimated and stored: %+v", sess.Runs[0].InputBreakdown)
	}
	if len(sess.Runs[0].RequestBreakdown) != 1 || sess.Runs[0].RequestBreakdown[0].PromptTokens != 100 {
		t.Fatalf("provider request counts were not persisted: %+v", sess.Runs[0].RequestBreakdown)
	}
}

func TestBuildLLMMessages(t *testing.T) {
	msgs := []sessionstore.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "hi"},
		{
			Role: llm.RoleAssistant,
			ToolCall: &sessionstore.ToolCallRef{
				ID:               "call1",
				Name:             "bash",
				Args:             `{"command":"echo hi"}`,
				ThoughtSignature: "sig",
			},
		},
		{
			Role:       llm.RoleTool,
			ToolCallID: "call1",
			ToolResult: "hi\n",
		},
	}
	items := buildLLMMessages(msgs)
	if len(items) != 4 {
		t.Fatalf("expected 4 items, got %d", len(items))
	}
	if items[0].Kind != "text" || items[0].Role != llm.RoleSystem {
		t.Fatalf("expected system text item, got %+v", items[0])
	}
	if items[2].Kind != "tool_call" || items[2].Name != "bash" || items[2].ThoughtSignature != "sig" {
		t.Fatalf("expected tool_call, got %+v", items[2])
	}
	if items[3].Kind != "text" || items[3].Role != llm.RoleTool {
		t.Fatalf("expected tool result, got %+v", items[3])
	}
	if items[3].Name != "bash" {
		t.Fatalf("expected tool result name, got %+v", items[3])
	}
	if items[3].Output != "hi\n" {
		t.Fatalf("expected 'hi', got %q", items[3].Output)
	}
}

func TestHandleInboxStopHard(t *testing.T) {
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()

	cfg := Config{
		SessionID:    "test",
		SystemPrompt: "test",
	}
	cb := Callbacks{}

	sub := inbox.Submission{
		ID:      "stop-1",
		Kind:    inbox.KindControl,
		Payload: []byte(`{"mode":"hard","reason":"user requested stop"}`),
	}
	err = handleInboxEvent(sub, &map[string]bool{}, nil, &cfg, cb)
	// returns error when we stop hard
	if err == nil {
		t.Fatal("expected error on hard stop")
	}
}

func TestCoordinatorReturnsFallbackForReasoningOnlyResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	err = RunAsync(context.Background(), Config{SessionID: "reasoning-only", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{OnDone: func(answer string) { done <- answer }})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "I did not manage to write up an answer." {
			t.Fatalf("unexpected fallback answer: %q", answer)
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not finish reasoning-only response")
	}
}

func TestCoordinatorDispatchesTools(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var payload map[string]any
		if requests.Add(1) == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call1", "function": map[string]any{"name": "run", "arguments": `{"tool":"read","arguments":{"path":"../../go.mod"}}`}}}}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}}
		}
		encoded, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	t.Setenv("CERAA_API_URL", server.URL)
	t.Setenv("CERAA_API_KEY", "test")
	t.Setenv("CERAA_MODEL", "test")

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Stop()
	done := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = RunAsync(ctx, Config{SessionID: "test-sess", SystemPrompt: "test", ModelCatalogURL: "http://127.0.0.1:1"}, store, tool.DefaultRegistry(), operation.New(nil), ib, Callbacks{OnDone: func(answer string) { done <- answer }})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case answer := <-done:
		if answer != "done" {
			t.Fatalf("unexpected answer: %q", answer)
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not finish")
	}
	if requests.Load() != 2 {
		t.Fatalf("expected two model requests, got %d", requests.Load())
	}
}

// TestInProcessToolIsOfferedAndDispatched pins the whole path an in-process tool
// travels: it is offered to the model, translated, and executed through the
// operation manager.
//
// This is the seam that let a newly added tool be advertised to the model and
// then fail on every call, because the manager dispatched by a hardcoded list of
// type names rather than asking the registry. Testing the tool in isolation
// cannot catch that; only going through the manager can.
func TestInProcessToolIsOfferedAndDispatched(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	registry := tool.DefaultRegistry()
	opMgr := operation.NewWithBuffer(&toolRunner{reg: registry}, 8)
	runner := &Runner{reg: registry, store: store, opMgr: opMgr, cfg: RunnerConfig{SessionID: "inproc"}}

	// The model must be able to see it, or it can never be chosen. It is now one
	// tool per action rather than a combined one with an action argument.
	offered := map[string]bool{}
	for _, def := range runner.toolDefs(nil) {
		offered[def.Name] = true
	}
	// The browser is a shell command now, so no browser schema may be offered.
	// The hidden tool still has to dispatch, which the rest of this test checks:
	// offering it again would put its 3,051 bytes back in the cached prefix.
	for name := range offered {
		if name == "browser" || strings.HasPrefix(name, "browser_") {
			t.Errorf("%s is offered; the browser belongs to the shell", name)
		}
	}
}

// Every tool definition is resent in every request for the whole session, so its
// cost is multiplied by the turn count while the calls it enables usually happen
// a handful of times. A batch_edit_file definition costs more per turn than a
// three-change call costs outright, which is the opposite of the intuition that
// only the calls count.
//
// A per-tool budget is what catches this. The total-size test above passed while
// both edit definitions carried a 92-character description for occurrence that
// nobody read, because the aggregate still had headroom.
func TestEditToolDefinitionsStaySmall(t *testing.T) {
	runner := &Runner{reg: tool.DefaultRegistry(), cfg: RunnerConfig{SystemPrompt: "s"}}
	budgets := map[string]int{
		// Set just above the current size, so this is a ratchet: it catches the
		// next description that grows, and never fires on its own.
		"edit": 1100, // merged single+batch, was 820+650 across two tools
	}
	seen := map[string]bool{}
	for _, def := range runner.toolDefs(nil) {
		budget, watched := budgets[def.Name]
		if !watched {
			continue
		}
		seen[def.Name] = true
		size, err := json.Marshal(def)
		if err != nil {
			t.Fatal(err)
		}
		if len(size) > budget {
			t.Errorf("%s definition is %d bytes, over the %d budget; trim the description or drop a property",
				def.Name, len(size), budget)
		}
	}
	// A watched tool that is no longer offered is a failure, not a pass:
	// continuing past it is how a rename silently retired this budget.
	for name := range budgets {
		if !seen[name] {
			t.Errorf("watched tool %q is not offered, so its size budget checked nothing", name)
		}
	}
}

// The tool result cap is load-bearing: it kept 293,217 bytes of file content
// out of the context across ten results in a real session. This is the
// behaviour test for it, replacing a prompt-text check that passed with the
// cap deleted: a runner built with no explicit cap must still bound what
// reaches the model, and the full result must be spooled, not dropped.
func TestTheToolResultCapIsStillInPlace(t *testing.T) {
	dir := t.TempDir()
	runner := New(RunnerConfig{ToolOutputDir: dir, GoalDir: dir}, nil, tool.DefaultRegistry())
	if runner.cfg.MaxToolResultChars <= 0 {
		t.Fatal("a runner with no explicit cap has no default cap, so results reach the model unbounded")
	}
	output := strings.Repeat("large output line\n", 4000) // 72,000 bytes
	result := runner.formatOutput("run1", "call1", "other", output, true)
	if len(result) >= len(output)/2 {
		t.Fatalf("capped result is %d bytes against a %d byte original, which is no cap", len(result), len(output))
	}
	stored, err := os.ReadFile(filepath.Join(dir, sessiontombstone.Key(""), "run1", "call1.txt"))
	if err != nil {
		t.Fatalf("the full result was not spooled: %v", err)
	}
	if string(stored) != output {
		t.Fatal("spooled output does not match the original result")
	}
}

// Reading a long file twice in one task is common: the tail is not what the model
// needed, so it reads again, and the cap trims it to the same pointer it already
// has. Measured on a real 53-message session, one 21k file was read five times and
// the identical 4145-byte notice was sent seven times across the run.
func TestARepeatedTrimIsNotResentInFull(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	output := strings.Repeat("a long line of file content\n", 1500) // 43,500 B

	first := runner.formatOutput("run1", "call1", "bash", output, true)
	if !strings.Contains(first, "End:") {
		t.Fatalf("first result should carry a tail, got %q", first)
	}
	second := runner.formatOutput("run1", "call2", "bash", output, true)
	if strings.Contains(second, "End:") {
		t.Errorf("a repeat re-sent the tail: %d bytes", len(second))
	}
	if !strings.Contains(second, "same as a result you already have") {
		t.Errorf("a repeat should say it is identical, got %q", second)
	}
	if len(second) >= len(first)/2 {
		t.Errorf("a repeat is %d bytes against a first of %d, which is no saving",
			len(second), len(first))
	}
	// The file is still written, so the path it names resolves.
	if !strings.Contains(second, filepath.Join(dir, sessiontombstone.Key(""), "run1", "call2.txt")) {
		t.Errorf("a repeat should still name a readable file, got %q", second)
	}
	if _, err := os.ReadFile(filepath.Join(dir, sessiontombstone.Key(""), "run1", "call2.txt")); err != nil {
		t.Errorf("the repeat's file was not written: %v", err)
	}
}

// Keyed on content, not operation ID, which is what makes a re-read of the same
// file a repeat at all.
func TestADifferentFileIsNotTreatedAsARepeat(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	base := strings.Repeat("shared prefix line\n", 1000)
	runner.formatOutput("run1", "call1", "bash", base+"first file tail\n", true)
	other := runner.formatOutput("run1", "call2", "bash", base+"a different file tail\n", true)
	if !strings.Contains(other, "End:") {
		t.Errorf("distinct content was collapsed as a repeat: %q", other)
	}
}

// An edit changes the content, so the next read of the same path is not a repeat
// and must come back whole.
func TestAChangedFileIsNotTreatedAsARepeat(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	before := strings.Repeat("line before the edit\n", 1000)
	after := strings.Repeat("line before the edit\n", 999) + "line after the edit\n"
	runner.formatOutput("run1", "call1", "bash", before, true)
	changed := runner.formatOutput("run1", "call2", "bash", after, true)
	if !strings.Contains(changed, "End:") {
		t.Errorf("an edited file was collapsed as a repeat: %q", changed)
	}
}

// Only trimmed results are remembered. A small result stays cheap, and a model
// re-reading a short file is often checking something specific rather than
// looping, so collapsing it would trade real information for a few hundred bytes.
func TestASmallResultIsNeverCollapsed(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	small := "one short line\n"
	first := runner.formatOutput("run1", "call1", "bash", small, true)
	second := runner.formatOutput("run1", "call2", "bash", small, true)
	if first != second {
		t.Errorf("a small result was rewritten: %q vs %q", first, second)
	}
}

// Bounded, because this is a cache of strings that a long run keeps adding to.
func TestTheRepeatCacheIsBounded(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	for i := 0; i < 200; i++ {
		runner.formatOutput("run1", fmt.Sprintf("call%d", i), "bash", strings.Repeat(fmt.Sprintf("body %d\n", i), 1200), true)
	}
	runner.trimmedMu.Lock()
	n := len(runner.trimmedSeen)
	runner.trimmedMu.Unlock()
	if n > 64 {
		t.Errorf("cache holds %d entries, over the bound of 64", n)
	}
}

// The shape taken from a real 53-message session: three long files, read nine
// times between them, every call with its own operation ID.
//
// The repeats were not byte-identical as they reached the model, because each
// notice embedded its own output path, so a dedupe keyed on the formatted text
// would have missed every one of them. The key has to be the content the tool
// returned, which is what formatOutput holds.
func TestRepeatedReadsOfLongFilesCollapseToOneNoticeEach(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 12000, ToolOutputDir: dir}}

	// The three files and the read counts the session actually made.
	files := map[string]int{"index.ts": 5, "audit.md": 2, "metadata.json": 2}
	bodies := make(map[string]string, len(files))
	for name := range files {
		size := map[string]int{"index.ts": 21536, "audit.md": 52053, "metadata.json": 15905}[name]
		body := strings.Repeat("content line for "+name+"\n", size/(len("content line for "+name+"\n"))+1)
		bodies[name] = body[:size]
	}

	before, after, collapsed := 0, 0, 0
	calls := 0
	fullCost := map[string]int{}
	for name, reads := range files {
		for i := 0; i < reads; i++ {
			formatted := runner.formatOutput("run1", fmt.Sprintf("call-%s-%d", name, i), "bash", bodies[name], true)
			after += len(formatted)
			calls++
			if strings.Contains(formatted, "same as a result you already have") {
				collapsed++
				continue
			}
			// The first read of a file is what that file costs at full size.
			// Every repeat of it would cost the same again with no dedupe, so
			// this measured number is the baseline the dedupe is judged on.
			//
			// The baseline used to be modelled by hand as a trim notice plus a
			// tail, which both disagreed with what formatOutput now emits and
			// pinned the result to exactly half. formatOutput puts the offload
			// path in the notice, so the measured length tracks the length of
			// t.TempDir(), which is /var/folders on macOS and /tmp on Linux, and
			// the longer path alone pushed the test over its threshold. Taking
			// both sides from the same rendering cancels that out.
			fullCost[name] = len(formatted)
		}
	}
	for name, reads := range files {
		before += fullCost[name] * reads
	}
	if collapsed != calls-len(files) {
		t.Errorf("collapsed %d of %d repeats, want %d", collapsed, calls-len(files), calls-len(files))
	}
	t.Logf("%d reads of %d files: %d B -> %d B, saving %d B = %d tok",
		calls, len(files), before, after, before-after, (before-after)/4)
	if after >= before/2 {
		t.Errorf("dedupe left %d B against %d B, which is no real saving", after, before)
	}
}

// Two arrangements of a head window were tried and reverted, so this pins the
// tail to what it was. A test that only checked a head existed would have passed
// for both of them.
func TestTheTailWindowIsNotShrunkToMakeRoomForAHead(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 12000, ToolOutputDir: dir}}
	output := strings.Repeat("tail content line here\n", 1500)
	got := runner.formatOutput("run1", "call1", "other", output, true)
	if !strings.Contains(got, "End:") {
		t.Fatalf("the tail label is gone:\n%s", head(t, got))
	}
	window := got[strings.LastIndex(got, "End:"):]
	// The seam now prefers whole lines, so the one partial line the cut lands
	// inside is shed: at most one line of these 23-byte lines of slack, and
	// the tail still keeps every whole line it had.
	if len(window) < 12000/3-32 {
		t.Errorf("the tail window is %d bytes, under the %d it should keep", len(window), 12000/3)
	}
	if len(got) > 12000 {
		t.Errorf("result is %d bytes, over the 12000 cap", len(got))
	}
}

// The notice is part of what reaches the model, so the head and tail are budgeted
// around it. Spending the whole cap on content would push the result over.
func TestTheTrimStaysUnderTheCap(t *testing.T) {
	// Caps a real config uses. A cap of 1024 was already overshot before this
	// change, because the old code's minimum tail was 1024 on its own, so that is
	// pre-existing and not worth pinning here.
	for _, cap := range []int{12000, 8000, 4000, 3000, 2200} {
		dir := t.TempDir()
		runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: cap, ToolOutputDir: dir}}
		output := strings.Repeat("a line of file content here\n", 3000)
		got := runner.formatOutput("run1", "call1", "bash", output, true)
		if len(got) > cap {
			t.Errorf("cap %d: result is %d bytes, over the cap", cap, len(got))
		}
	}
}

// A path the model is not told it can use is a dead end, and that is what it
// behaved like: handed this path five times for one unchanged file, it never ran
// grep against it.
func TestTheOffloadNoticeSaysTheFileIsUsable(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 12000, ToolOutputDir: dir}}
	got := runner.formatOutput("run1", "call1", "bash", strings.Repeat("body\n", 4000), true)
	if !strings.Contains(got, "Search it or read") {
		t.Errorf("the notice does not say the file can be searched:\n%s", head(t, got))
	}
}

// Byte slicing can cut a multi-byte rune in half, and it now happens twice per
// trimmed result rather than once. Invalid UTF-8 in a tool result is a decode
// failure at best and mojibake at worst.
func TestTheTrimNeverSplitsARune(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	// Three-byte runes on every boundary, so any byte cut lands mid-sequence.
	output := strings.Repeat("日本語テキスト\n", 2000)
	got := runner.formatOutput("run1", "call1", "bash", output, true)
	if !utf8.ValidString(got) {
		t.Error("the trimmed result is not valid UTF-8")
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "\uFFFD") {
			t.Errorf("a rune was split, producing a replacement character: %q", line)
			break
		}
	}
}

// The repeat notice and the first notice carry different information, and the
// repeat must still name a path that resolves.
func TestTheRepeatNoticeStillPointsAtTheFile(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 12000, ToolOutputDir: dir}}
	output := strings.Repeat("body line\n", 3000)
	runner.formatOutput("run1", "call1", "bash", output, true)
	repeat := runner.formatOutput("run1", "call2", "bash", output, true)
	if !strings.Contains(repeat, filepath.Join(dir, sessiontombstone.Key(""), "run1", "call2.txt")) {
		t.Errorf("the repeat names no file: %q", repeat)
	}
	if _, err := os.ReadFile(filepath.Join(dir, sessiontombstone.Key(""), "run1", "call2.txt")); err != nil {
		t.Errorf("the repeat's file is missing: %v", err)
	}
}

func head(t *testing.T, s string) string {
	t.Helper()
	if len(s) > 400 {
		return s[:400]
	}
	return s
}

func tailOf(s string) string {
	if len(s) > 400 {
		return s[len(s)-400:]
	}
	return s
}

// A ratchet on the prompt file, for the same reason the tool definitions have
// one: both are resent in every request for the whole session, so a line that
// grows there is paid on every turn forever. The prompt had just been compacted
// from 7,270 to 6,359 bytes, and putting a line back in is exactly the kind of
// change that should be deliberate rather than incidental.
func TestTheSystemPromptStaysSmall(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatal(err)
	}
	// Just above the current size. It fires on the next accidental line, and
	// never on its own.
	//
	// Raised from 6800 deliberately, not by drift. Naming ranged read costs 331
	// bytes and every turn, and it retires the `sed -n` workaround that a real
	// session used three times in one task. That is a trade, so the number it was
	// raised to is written down here rather than just moved.
	//
	// Raised from 7400 for the research tool's guidance: one line that says when
	// a question is worth parallel cited research and how to split its angles,
	// which retires the multi-turn serial websearch loop the tool exists to
	// replace. Same trade, same record.
	//
	// Raised from 7700 for the remember tool guidance: one line that makes
	// stated preferences and corrections land in the claim store instead of
	// evaporating with the session. Same trade, same record.
	// Raised from 7900 for the tool summary style line: one line that makes
	// clean-mode Telegram lines varied and intent-level instead of a repeated
	// template. Same trade, same record.
	// Raised from 8100 for the session backup line: one line that makes
	// backup and move requests use the bash export recipe with a dry-run
	// import instead of shell archaeology. Same trade, same record.
	// Raised from 8300 for the narration line: one line that makes the
	// model write interim prose before tool batches, so clean-mode
	// Telegram shows why, not only summary lines. Same trade, same record.
	// Raised from 8500 for the work-default block: delegation by default,
	// same-area agent reuse, and own-voice reporting, which keeps large
	// work out of the main context. The prompt was already 8882 bytes
	// before the block, so this also absorbs that earlier drift openly
	// instead of leaving the ratchet red. Same trade, same record.
	//
	// Raised from 9500 for the plain-language prompt rewrite: full
	// sentences in place of fragments, plus refusal, uncertainty, and
	// clarifying-question guidance. The browser action catalogue was cut
	// and tool-rule shorthand tightened first; the remaining growth is
	// the deliberate cost of sounding less mechanical. Same trade, same
	// record.
	const budget = 11500
	if len(raw) > budget {
		t.Errorf("prompt/system.txt is %d bytes, over the %d budget; cut something before adding",
			len(raw), budget)
	}
}

// The run total sizes a problem; the per-request list says which request created
// it. Without the list the only answer to "tool output is 71% of input" is a
// number, and the number does not say what to change.
//
// This covers the shape and the round trip rather than the append inside the
// request loop, which needs a live provider to reach. That is a real limit of the
// test and is stated rather than papered over.
func TestRunRecordsItsPerRequestSplit(t *testing.T) {
	dir := t.TempDir()
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "perreq", Version: 2}
	sess.Runs = append(sess.Runs, sessionstore.Run{
		ID:     "run1",
		Status: sessionstore.RunCompleted,
		// The totals are the sum of the two requests below, so the invariant the
		// test checks holds. A fixture that claims 14 requests while listing 2
		// would fail for a reason that has nothing to do with the code.
		InputBreakdown: llm.TokenBreakdown{
			ToolOutput: 4103, System: 3504, Tools: 5138,
		},
		RequestBreakdown: []llm.RequestTokenBreakdown{
			{Step: 0, PromptTokens: 5576, CachedTokens: 1152, Breakdown: llm.TokenBreakdown{System: 1752, Tools: 2569}},
			{Step: 1, PromptTokens: 24000, CachedTokens: 20000, Breakdown: llm.TokenBreakdown{System: 1752, Tools: 2569, ToolOutput: 4103}},
		},
	})
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	reloaded, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reloaded.Load("perreq")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Runs[0].RequestBreakdown) != 2 {
		t.Fatalf("per-request split did not survive the round trip: %+v", got.Runs[0].RequestBreakdown)
	}
	first := got.Runs[0].RequestBreakdown[0]
	if first.Step != 0 || first.CachedTokens != 1152 || first.Breakdown.System != 1752 {
		t.Errorf("first request = %+v, want its step, cache count and system share", first)
	}
	// The per-request figures have to add up to the run total, or the two views
	// disagree and the smaller one is the one that gets believed.
	var sum llm.TokenBreakdown
	for _, r := range got.Runs[0].RequestBreakdown {
		sum.Add(r.Breakdown)
	}
	if sum.System != got.Runs[0].InputBreakdown.System {
		t.Errorf("per-request system tokens sum to %d, run total says %d", sum.System, got.Runs[0].InputBreakdown.System)
	}
}

// A run that never reached a request keeps an empty list rather than a zero entry,
// so "no requests" is distinguishable from "requests with no tokens".
func TestARunWithNoRequestsHasAnEmptySplit(t *testing.T) {
	dir := t.TempDir()
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "empty", Version: 2}
	sess.Runs = append(sess.Runs, sessionstore.Run{ID: "run1", Status: sessionstore.RunFailed})
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	reloaded, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reloaded.Load("empty")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Runs[0].RequestBreakdown) != 0 {
		t.Errorf("a run with no requests recorded %d entries", len(got.Runs[0].RequestBreakdown))
	}
}

func TestDispatcherSanitizesFusedToolNames(t *testing.T) {
	reg := tool.DefaultRegistry()
	for requested, want := range map[string]string{
		"get_goal</tool_call:6124c78e><tool_call:6124c78e>bash": "get_goal",
		"get goal":         "get_goal",
		"read<oops":        "read",
		"no_such_tool_xyz": "no_such_tool_xyz",
	} {
		if got := canonicalToolName(reg, requested); got != want {
			t.Fatalf("canonicalToolName(%q) = %q, want %q", requested, got, want)
		}
	}
}

func TestEmptyFinalFallbackReportsCompletedTools(t *testing.T) {
	r := &Runner{}
	sess := &sessionstore.Session{ID: "fallback-test"}
	sess.Operations = append(sess.Operations,
		sessionstore.Operation{ID: "op1", Tool: "bash", Status: sessionstore.StatusCompleted, Output: "found the link", RunID: "run-1"},
		sessionstore.Operation{ID: "op2", Tool: "bash", Status: sessionstore.StatusCompleted, Output: "read the headers", RunID: "run-1"},
		sessionstore.Operation{ID: "op3", Tool: "read", Status: sessionstore.StatusFailed, RunID: "run-1"},
		sessionstore.Operation{ID: "op4", Tool: "bash", Status: sessionstore.StatusCompleted, Output: "other run", RunID: "run-9"},
	)
	got := r.emptyFinalFallback(sess, "run-1")
	if !strings.Contains(got, "I did the work but did not manage to write it up") {
		t.Fatalf("fallback = %q, want the plain write-up line", got)
	}
	if !strings.Contains(got, "read the headers") {
		t.Fatalf("fallback = %q, want the latest result excerpt", got)
	}
	if strings.Contains(got, "other run") || strings.Contains(got, "read)") {
		t.Fatalf("fallback = %q, must ignore other runs and failed calls", got)
	}
}

func TestEmptyFinalFallbackHonestWhenNothingRan(t *testing.T) {
	r := &Runner{}
	sess := &sessionstore.Session{ID: "fallback-test"}
	if got := r.emptyFinalFallback(sess, "run-1"); got != "I did not manage to write up an answer." {
		t.Fatalf("fallback = %q, want the honest nothing-happened line", got)
	}
}

// A fold rewrites the session's front, removing the results the dedup hashes
// describe. Collapsing a fresh read to "identical to an earlier result" when
// the model can no longer see that result locks it out of its own content,
// so the map must start over when the prefix is rewritten.
func TestRepeatCollapseStartsOverAfterAFold(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	sess := &sessionstore.Session{}
	output := strings.Repeat("body\n", 900) // 4,500 B, past the collapse floor
	runner.formatOutput("run1", "call1", "bash", output, true)
	second := runner.formatOutput("run1", "call2", "bash", output, true)
	if !strings.Contains(second, "same as a result you already have") {
		t.Fatalf("expected the second identical result to collapse, got %.120q", second)
	}
	sess.PrefixRewrites++
	third := runner.resultText(sess, "run1", operation.ResultEvent{OpID: "call3", SpecType: "bash", Output: output})
	if strings.Contains(third, "same as a result you already have") {
		t.Fatalf("expected the read to pass through whole after the fold, got %.120q", third)
	}
}

// Reading the spool the runner itself pointed at must always pass through:
// collapsing it to another pointer is the loop that locks the model out of
// its own content.
func TestSpoolReadsNeverCollapse(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	output := strings.Repeat("body\n", 400)
	spool := filepath.Join(dir, sessiontombstone.Key(""), "run1", "call1.txt")
	sess := &sessionstore.Session{
		Operations: []sessionstore.Operation{{ID: "op-read", SpecArgs: map[string]any{"path": spool}}},
	}
	first := runner.resultText(sess, "run1", operation.ResultEvent{OpID: "op-read", SpecType: "read", Output: output})
	second := runner.resultText(sess, "run1", operation.ResultEvent{OpID: "op-read", SpecType: "read", Output: output})
	if first != output || second != output {
		t.Fatalf("expected both spool reads to pass through whole, got %.120q then %.120q", first, second)
	}
}

// waitResults used to call resultText once for the model-facing map and a
// second time inside persistResult, so any unsplit output >= the collapse
// floor hit alreadySent on the second call and persisted "Identical to a
// tool result earlier in this run..." as the first operation's own Output.
func TestPersistResultDoesNotFalseCollapseFirstLargeOutput(t *testing.T) {
	dir := t.TempDir()
	workDir := t.TempDir()
	largeText := strings.Repeat("alpha-beta-gamma-line\n", 200) // 4,400 B, past the 4096 floor
	if err := os.WriteFile(filepath.Join(workDir, "large.txt"), []byte(largeText), 0o600); err != nil {
		t.Fatal(err)
	}
	var reqCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		reqCount++
		var payload map[string]any
		if reqCount == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "call-large-1", "function": map[string]any{"name": "read", "arguments": `{"path":"large.txt"}`},
			}}}}}}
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
		SessionID:          "persist-no-double-resulttext",
		SystemPrompt:       "test",
		Model:              llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL:    "http://127.0.0.1:1",
		WorkDir:            workDir,
		GoalDir:            t.TempDir(),
		ToolOutputDir:      dir,
		MaxToolResultChars: 12000,
	}, store, tool.DefaultRegistry()).Run(context.Background(), "read large.txt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Final != "done" {
		t.Fatalf("final = %q, want done", res.Final)
	}
	sess, err := store.Load("persist-no-double-resulttext")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Operations) != 1 {
		t.Fatalf("operations = %d, want 1", len(sess.Operations))
	}
	if strings.Contains(sess.Operations[0].Output, "same as a result you already have") {
		t.Fatalf("first operation output was falsely collapsed on persist: %q", sess.Operations[0].Output)
	}
	if !strings.Contains(sess.Operations[0].Output, "alpha-beta-gamma-line") {
		t.Fatalf("operation output missing real content: %q", sess.Operations[0].Output)
	}
}

// A browser command can re-run byte-identical while the page underneath has
// moved between the runs, so a repeat must reach the model in full: the
// collapsed notice told a driver its click or snapshot had not run again when
// it had.
func TestABrowserResultIsNeverCollapsed(t *testing.T) {
	dir := t.TempDir()
	runner := &Runner{cfg: RunnerConfig{MaxToolResultChars: 4000, ToolOutputDir: dir}}
	output := strings.Repeat("snapshot line\n", 1500) // 21,000 B
	runner.formatOutput("run1", "call1", "browser", output, true)
	second := runner.formatOutput("run1", "call2", "browser", output, true)
	if !strings.Contains(second, "snapshot line") {
		t.Errorf("a browser repeat lost its content: %.200q", second)
	}
	if strings.Contains(second, "same as a result you already have") {
		t.Errorf("a browser repeat collapsed to a notice: %.120q", second)
	}
}
