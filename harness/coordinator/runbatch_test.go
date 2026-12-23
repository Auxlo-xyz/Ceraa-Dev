package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

func TestExpandRunBatch(t *testing.T) {
	units, errMsg := expandRunBatch(llm.StreamedToolCall{
		Name:      runBatchToolName,
		Arguments: `{"calls":[{"tool":"alpha","arguments":{"x":1}},{"tool":"beta","arguments":{}}]}`,
	})
	if errMsg != "" {
		t.Fatalf("rejected: %s", errMsg)
	}
	if len(units) != 2 || units[0].Name != "alpha" || units[1].Name != "beta" {
		t.Fatalf("units = %+v", units)
	}
	if units[0].Arguments != `{"x":1}` {
		t.Fatalf("arguments = %q", units[0].Arguments)
	}
}

func TestExpandRunBatchRejects(t *testing.T) {
	cases := []struct{ name, args string }{
		{"not json", `nope`},
		{"no calls", `{"calls":[]}`},
		{"self call", `{"calls":[{"tool":"run_batch","arguments":{}}]}`},
		{"missing arguments", `{"calls":[{"tool":"alpha"}]}`},
		{"missing tool", `{"calls":[{"arguments":{}}]}`},
	}
	for _, tc := range cases {
		if _, msg := expandRunBatch(llm.StreamedToolCall{Name: runBatchToolName, Arguments: tc.args}); msg == "" {
			t.Errorf("%s: accepted", tc.name)
		}
	}
	var b strings.Builder
	b.WriteString(`{"calls":[`)
	for i := 0; i <= maxBatchCalls; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"tool":"alpha","arguments":{}}`)
	}
	b.WriteString(`]}`)
	if _, msg := expandRunBatch(llm.StreamedToolCall{Name: runBatchToolName, Arguments: b.String()}); msg == "" {
		t.Error("over the cap: accepted")
	}
}

func TestAggregateBatchesKeepsOrder(t *testing.T) {
	sess := &sessionstore.Session{Operations: []sessionstore.Operation{{ID: "call_1", Status: sessionstore.StatusPending}}}
	prepared := []preparedTool{
		{call: llm.StreamedToolCall{ID: "call_1#0"}, tool: windowTestTool{name: "alpha"}, batchParent: "call_1", batchIndex: 0},
		{call: llm.StreamedToolCall{ID: "call_1#1"}, tool: windowTestTool{name: "beta"}, batchParent: "call_1", batchIndex: 1},
	}
	results := map[string]string{"call_1#0": "first", "call_1#1": "second"}
	(&Runner{}).aggregateBatches(sess, prepared, results)

	got := results["call_1"]
	if !strings.Contains(got, "[1] alpha\nfirst") || !strings.Contains(got, "[2] beta\nsecond") {
		t.Fatalf("aggregate = %q", got)
	}
	if strings.Index(got, "alpha") > strings.Index(got, "beta") {
		t.Error("sub-results are not in request order")
	}
	if sess.Operations[0].Status != sessionstore.StatusCompleted || sess.Operations[0].Output != got {
		t.Errorf("parent row not closed: %+v", sess.Operations[0])
	}
}

func TestToolDefsDeclaresRunBatch(t *testing.T) {
	r := New(RunnerConfig{}, nil, tool.NewRegistry())
	found := false
	for _, d := range r.toolDefs(nil) {
		if d.Name == runBatchToolName {
			found = true
		}
	}
	if !found {
		t.Error("run_batch is not declared to the model")
	}
}

// One run_batch call becomes several prepared items, each with its own
// operation row and derived id, while the parent keeps one result slot.
func TestPrepareToolsExpandsRunBatch(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(windowTestTool{name: "alpha", desc: "first"})
	r := New(RunnerConfig{SessionID: "batch", GoalDir: t.TempDir()}, store, reg)
	sess := &sessionstore.Session{ID: "batch"}

	call := llm.StreamedToolCall{ID: "call_b", Name: runBatchToolName, Arguments: `{"calls":[{"tool":"alpha","arguments":{}},{"tool":"alpha","arguments":{}}]}`}
	prepared, results, _, err := r.prepareTools(context.Background(), sess, "run1", []llm.StreamedToolCall{call})
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 2 {
		t.Fatalf("prepared %d items, want 2", len(prepared))
	}
	if prepared[0].call.ID != "call_b#0" || prepared[1].call.ID != "call_b#1" {
		t.Fatalf("derived ids = %q, %q", prepared[0].call.ID, prepared[1].call.ID)
	}
	if prepared[0].batchParent != "call_b" || prepared[1].batchIndex != 1 {
		t.Fatalf("batch position lost: %+v %+v", prepared[0], prepared[1])
	}
	if _, ok := results["call_b"]; !ok {
		t.Error("parent has no result slot")
	}
	rows := 0
	for _, op := range sess.Operations {
		if op.ID == "call_b" || strings.HasPrefix(op.ID, "call_b#") {
			rows++
		}
	}
	if rows != 3 {
		t.Errorf("operation rows = %d, want parent plus two sub-calls", rows)
	}
}

// End to end: one run_batch call is executed in a single model turn, and the
// transcript carries one tool message with both results in request order.
func TestRunExecutesRunBatchAsOneTurn(t *testing.T) {
	var (
		mu       sync.Mutex
		requests int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		var payload map[string]any
		if n == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0,
					"id":    "call_b",
					"function": map[string]any{
						"name":      runBatchToolName,
						"arguments": `{"calls":[{"tool":"alpha","arguments":{}},{"tool":"alpha","arguments":{}}]}`,
					},
				}},
			}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}}
		}
		encoded, _ := json.Marshal(payload)
		fmt.Fprintf(w, "data: %s\n\n", encoded)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(windowTestTool{name: "alpha", desc: "first"})
	var (
		evMu   sync.Mutex
		events []string
	)
	runner := New(RunnerConfig{
		SessionID:       "batchrun",
		SystemPrompt:    "STATIC",
		Model:           llm.FromProvider(server.URL, "test", "test"),
		ModelCatalogURL: "http://127.0.0.1:1",
		GoalDir:         t.TempDir(),
		MaxRequests:     4,
		Callbacks: Callbacks{
			OnToolStart: func(id, name string, args map[string]any, _ string) {
				evMu.Lock()
				events = append(events, "start:"+name)
				evMu.Unlock()
			},
			OnToolDone: func(id, name string, result operation.ResultEvent) {
				evMu.Lock()
				events = append(events, "done:"+name)
				evMu.Unlock()
			},
		},
	}, store, reg)
	if _, err := runner.Run(context.Background(), "batch please"); err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load("batchrun")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	// One request for the batch, one for the answer: the two sub-calls did not
	// each cost a turn.
	if got != 2 {
		t.Errorf("model requests = %d, want 2", got)
	}
	var toolResults []string
	for _, m := range sess.Messages {
		if m.Role == llm.RoleTool {
			toolResults = append(toolResults, m.ToolResult)
		}
	}
	if len(toolResults) != 1 {
		t.Fatalf("tool messages = %d, want 1: %v", len(toolResults), toolResults)
	}
	if !strings.Contains(toolResults[0], "[1] alpha") || !strings.Contains(toolResults[0], "[2] alpha") {
		t.Fatalf("aggregate = %q", toolResults[0])
	}

	// The parent is what the model called, so it has to be visible: announced
	// before its sub-calls and finished once they are aggregated.
	evMu.Lock()
	joined := strings.Join(events, ",")
	evMu.Unlock()
	parentStart := strings.Index(joined, "start:run_batch")
	if parentStart < 0 {
		t.Fatalf("the batch itself never announced: %q", joined)
	}
	if first := strings.Index(joined, "start:alpha"); first >= 0 && parentStart > first {
		t.Errorf("the batch line was announced after its sub-calls: %q", joined)
	}
	if !strings.Contains(joined, "done:run_batch") {
		t.Errorf("the batch line never finished: %q", joined)
	}
}

func TestExpandRunBatchScriptValidation(t *testing.T) {
	units, spec, errMsg := expandRunBatchScript(llm.StreamedToolCall{
		Name:      runBatchToolName,
		Arguments: `{"calls":[{"tool":"alpha","arguments":{},"as":"first"},{"tool":"beta","arguments":{}}],"return":"got ${first} and ${2}"}`,
	})
	if errMsg != "" || len(units) != 2 || spec.names[0] != "first" {
		t.Fatalf("units=%v spec=%+v err=%q", units, spec, errMsg)
	}
	for _, args := range []string{
		`{"calls":[{"tool":"alpha","arguments":{},"as":"a b"}]}`,
		`{"calls":[{"tool":"alpha","arguments":{},"as":"x"},{"tool":"beta","arguments":{},"as":"x"}]}`,
		`{"calls":[{"tool":"alpha","arguments":{}}],"return":"${nope}"}`,
		`{"calls":[{"tool":"alpha","arguments":{}}],"return":"${2}"}`,
	} {
		if _, _, msg := expandRunBatchScript(llm.StreamedToolCall{Name: runBatchToolName, Arguments: args}); msg == "" {
			t.Errorf("accepted %s", args)
		}
	}
}

func TestRenderBatchScriptWithholdsIntermediates(t *testing.T) {
	big := strings.Repeat("intermediate noise ", 500)
	spec := batchScript{tools: []string{"alpha", "beta", "gamma"}, names: []string{"a", "b", "c"}, ret: "final: ${c}"}
	out := renderBatchScript(spec, []string{big, big, "answer"})
	if strings.Contains(out, "intermediate noise") {
		t.Fatalf("intermediate leaked: %q", out[:200])
	}
	if !strings.Contains(out, "final: answer") || !strings.Contains(out, "2 intermediate result(s) withheld") {
		t.Fatalf("out = %q", out)
	}
	full := len(big)*2 + len("answer")
	t.Logf("script result %d chars vs classic aggregate ~%d chars (%.1f%% saved, ~%d tokens)",
		len(out), full, 100*(1-float64(len(out))/float64(full)), (full-len(out))/4)
}

func TestRenderBatchScriptSurfacesErrors(t *testing.T) {
	spec := batchScript{tools: []string{"alpha", "beta"}, names: []string{"", "b"}, ret: "${b}"}
	out := renderBatchScript(spec, []string{"Error: permission denied by user", "ok"})
	if !strings.Contains(out, "Step 1 (alpha) did not work: Error: permission denied") {
		t.Fatalf("error hidden: %q", out)
	}
	last := renderBatchScript(batchScript{tools: []string{"alpha", "beta"}, names: []string{"", ""}, ret: "last"},
		[]string{"first", "second"})
	if !strings.HasPrefix(last, "second") || strings.Contains(last, "first") {
		t.Fatalf("last = %q", last)
	}
}

func TestAggregateBatchesScriptParentCloses(t *testing.T) {
	sess := &sessionstore.Session{Operations: []sessionstore.Operation{{ID: "call_s", Status: sessionstore.StatusPending}}}
	r := &Runner{batchScripts: map[string]batchScript{
		"call_s": {tools: []string{"alpha", "beta"}, names: []string{"a", "b"}, ret: "${b}"},
	}}
	results := map[string]string{"call_s#0": "Error: denied", "call_s#1": "done"}
	r.aggregateBatches(sess, nil, results)
	if !strings.Contains(results["call_s"], "done") || !strings.Contains(results["call_s"], "Step 1 (alpha) did not work") {
		t.Fatalf("aggregate = %q", results["call_s"])
	}
	if sess.Operations[0].Status != sessionstore.StatusCompleted {
		t.Fatalf("parent not closed: %+v", sess.Operations[0])
	}
	if len(r.batchScripts) != 0 {
		t.Fatal("spec not consumed")
	}
}

func TestExpandRunBatchDependencies(t *testing.T) {
	_, spec, errMsg := expandRunBatchScript(llm.StreamedToolCall{
		Name:      runBatchToolName,
		Arguments: `{"calls":[{"tool":"reader","arguments":{"path":"${found}","cmd":"echo ${HOME}"}},{"tool":"finder","arguments":{},"as":"found"}],"return":"last"}`,
	})
	if errMsg != "" {
		t.Fatalf("forward reference rejected: %s", errMsg)
	}
	if len(spec.deps[0]) != 1 || spec.deps[0][0] != 1 {
		t.Fatalf("deps = %v, want call 1 depends on call 2 (unbound ${HOME} literal)", spec.deps)
	}
	for _, args := range []string{
		`{"calls":[{"tool":"a","arguments":{"x":"${b}"},"as":"a"},{"tool":"b","arguments":{"x":"${a}"},"as":"b"}]}`,
		`{"calls":[{"tool":"a","arguments":{"x":"${a}"},"as":"a"}]}`,
	} {
		if _, _, msg := expandRunBatchScript(llm.StreamedToolCall{Name: runBatchToolName, Arguments: args}); !strings.Contains(msg, "depends back on it") {
			t.Errorf("cycle accepted or wrong error: %q", msg)
		}
	}
	args := map[string]any{"path": "${found}", "nested": []any{map[string]any{"v": "pre ${found} post ${HOME}"}}, "summary": "Reading ${found}"}
	substituteBatchArguments(args, map[string]string{"found": "/tmp/x.txt"})
	if args["path"] != "/tmp/x.txt" {
		t.Fatalf("path = %v", args["path"])
	}
	if got := args["nested"].([]any)[0].(map[string]any)["v"]; got != "pre /tmp/x.txt post ${HOME}" {
		t.Fatalf("nested = %v", got)
	}
	if args["summary"] != "Reading ${found}" {
		t.Fatalf("summary substituted: %v", args["summary"])
	}
}

type echoTestTool struct{ name string }

func (t echoTestTool) Name() string        { return t.name }
func (t echoTestTool) Description() string { return "echo" }
func (t echoTestTool) Schema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}, "required": []string{"command"}}
}
func (t echoTestTool) Translate(args map[string]any) (operation.Spec, error) {
	return operation.Spec{Type: "shell", Args: map[string]any{"command": args["command"]}}, nil
}
func (t echoTestTool) TranslateResult(operation.Operation) string { return "" }
func (t echoTestTool) Run(operation.Spec) (string, error)         { return "", nil }

// Sequential script end to end: the second call's argument is built from
// the first call's result, intermediates stay out of the returned text,
// and the whole script still costs one model turn.
func TestRunExecutesSequentialRunBatch(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		var payload map[string]any
		if n == 1 {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0,
					"id":    "call_s",
					"function": map[string]any{
						"name":      runBatchToolName,
						"arguments": `{"calls":[{"tool":"finder","arguments":{"command":"printf /tmp/secret-path.txt"},"as":"found"},{"tool":"reader","arguments":{"command":"printf got-${found}"}}],"return":"last"}`,
					},
				}},
			}}}}
		} else {
			payload = map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}}
		}
		encoded, _ := json.Marshal(payload)
		fmt.Fprintf(w, "data: %s\n\n", encoded)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(echoTestTool{name: "finder"})
	reg.Register(echoTestTool{name: "reader"})
	runner := New(RunnerConfig{
		SessionID: "seqbatch", SystemPrompt: "STATIC",
		Model: llm.FromProvider(server.URL, "test", "test"), ModelCatalogURL: "http://127.0.0.1:1",
		GoalDir: t.TempDir(), MaxRequests: 4,
	}, store, reg)
	if _, err := runner.Run(context.Background(), "script please"); err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load("seqbatch")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got != 2 {
		t.Errorf("model requests = %d, want 2 (one script turn, one answer)", got)
	}
	var toolResults []string
	for _, m := range sess.Messages {
		if m.Role == llm.RoleTool {
			toolResults = append(toolResults, m.ToolResult)
		}
	}
	if len(toolResults) != 1 || !strings.Contains(toolResults[0], "got-/tmp/secret-path.txt") {
		t.Fatalf("tool results = %v", toolResults)
	}
	if strings.Contains(toolResults[0], "[1] finder") {
		t.Fatalf("intermediate leaked into context: %q", toolResults[0])
	}
	t.Logf("sequential script result %d chars; classic two-turn flow would also carry the intermediate result and a second tool catalogue", len(toolResults[0]))
}

func TestPrepareDeferredSkipsFailedDependency(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(echoTestTool{name: "reader"})
	r := New(RunnerConfig{SessionID: "skipbatch", GoalDir: t.TempDir()}, store, reg)
	_, spec, errMsg := expandRunBatchScript(llm.StreamedToolCall{
		Name:      runBatchToolName,
		Arguments: `{"calls":[{"tool":"finder","arguments":{"command":"false"},"as":"found"},{"tool":"reader","arguments":{"command":"printf ${found}"}}],"return":"last"}`,
	})
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	spec.started[0] = true
	r.batchScripts = map[string]batchScript{"call_f": spec}
	sess := &sessionstore.Session{ID: "skipbatch", Operations: []sessionstore.Operation{
		{ID: "call_f#0", Tool: "finder", Status: sessionstore.StatusFailed, Output: "Error: permission denied by user"},
	}}
	results := map[string]string{"call_f#0": "Error: permission denied by user"}
	dispatched, _, err := r.prepareDeferredBatches(context.Background(), sess, "run1", results)
	if err != nil {
		t.Fatal(err)
	}
	if len(dispatched) != 0 {
		t.Fatalf("dependent dispatched on failed input: %+v", dispatched)
	}
	if !strings.Contains(results["call_f#1"], "skipped because step 1 (finder) did not work") {
		t.Fatalf("skip not surfaced: %q", results["call_f#1"])
	}
}
