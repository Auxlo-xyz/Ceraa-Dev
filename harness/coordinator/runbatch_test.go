package coordinator

import (
	"context"
	"strings"
	"testing"

	"ceraa/harness/llm"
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
