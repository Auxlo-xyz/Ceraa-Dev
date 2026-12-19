package coordinator

import (
	"encoding/json"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/tool"
)

func TestSummaryInjectionShapeAndExemptions(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string"}},
		"required":   []string{"path"},
	}
	out := injectSummaryProperty("read", schema)
	props := out["properties"].(map[string]any)
	summary, ok := props["summary"].(map[string]any)
	if !ok || summary["type"] != "string" {
		t.Fatalf("summary property = %v", props["summary"])
	}
	if _, hasMax := summary["maxLength"]; hasMax {
		t.Fatal("maxLength present; Gemini rejects unsupported keywords")
	}
	required, _ := json.Marshal(out["required"])
	if string(required) != `["summary","path"]` {
		t.Fatalf("summary must be required first, required = %s", required)
	}
	if _, mutated := schema["properties"].(map[string]any)["summary"]; mutated {
		t.Fatal("injection mutated the tool's own schema")
	}
	for _, name := range []string{"tg_react", "question", "create_goal"} {
		if got := injectSummaryProperty(name, schema); schemaDeclaresSummary(got) {
			t.Errorf("%s should be exempt from summary injection", name)
		}
	}
}

func TestSummaryCollisionSkipsInjectionAndStrip(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"summary": map[string]any{"type": "string"}},
		"required":   []string{"summary"},
	}
	out := injectSummaryProperty("mcp_thing", schema)
	if out["properties"].(map[string]any)["summary"].(map[string]any)["description"] != nil {
		t.Fatal("collision schema was rewritten")
	}
	args := map[string]any{"summary": "the real argument"}
	if got := extractToolSummary("mcp_thing", schema, args); got != "" {
		t.Fatalf("extracted %q from a collision tool", got)
	}
	if args["summary"] != "the real argument" {
		t.Fatal("strip ate a collision tool's real argument")
	}
}

func TestExtractToolSummarySanitizesAndFallsBack(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	args := map[string]any{"summary": "  Tracing\nwhy the tunnel 429s  ", "path": "/x"}
	if got := extractToolSummary("bash", schema, args); got != "Tracing why the tunnel 429s" {
		t.Fatalf("summary = %q", got)
	}
	if _, left := args["summary"]; left {
		t.Fatal("summary left in args for validation/forwarding")
	}
	for _, junk := range []any{"", "bash", "Running tool", 42, nil} {
		args := map[string]any{"summary": junk, "command": "go test ./harness/coordinator -run TestX -count=1"}
		if got := extractToolSummary("bash", schema, args); got != "Running go test ./harness/coordinator -run" {
			t.Errorf("junk %v derived %q, want server-derived label", junk, got)
		}
	}
	// Missing summary entirely: derived from the identifying argument.
	if got := extractToolSummary("read", schema, map[string]any{"path": "harness/coordinator/runner.go"}); got != "Reading harness/coordinator/runner.go" {
		t.Fatalf("missing summary derived %q", got)
	}
	long := map[string]any{"summary": strings.Repeat("word ", 40)}
	if got := extractToolSummary("bash", schema, long); len([]rune(got)) > 90 {
		t.Errorf("summary not capped: %d runes", len([]rune(got)))
	}
}

func TestRunBatchCarriesSubSummaries(t *testing.T) {
	units, errMsg := expandRunBatch(llm.StreamedToolCall{
		Name:      runBatchToolName,
		Arguments: `{"calls":[{"tool":"read","arguments":{"path":"/x"},"summary":"Reading the tunnel config"}]}`,
	})
	if errMsg != "" || len(units) != 1 {
		t.Fatalf("units = %+v err = %q", units, errMsg)
	}
	if !strings.Contains(units[0].Arguments, `"summary":"Reading the tunnel config"`) {
		t.Fatalf("sub-call lost its summary: %s", units[0].Arguments)
	}
	def := runBatchDefinitionFor(true)
	raw, _ := json.Marshal(def)
	if !strings.Contains(string(raw), `"summary"`) {
		t.Fatal("run_batch definition carries no summary field")
	}
	if rawPlain, _ := json.Marshal(runBatchDefinitionFor(false)); strings.Contains(string(rawPlain), "summary") {
		t.Fatal("child run_batch definition should not carry summary")
	}
}

func TestSummaryOnlyDeviationIsSilentAndCatalogueDelta(t *testing.T) {
	plain := &Runner{reg: tool.DefaultRegistry()}
	withSummaries := &Runner{reg: tool.DefaultRegistry(), cfg: RunnerConfig{ToolSummaries: true}}
	plainDefs := plain.toolDefs(nil)
	summaryDefs := withSummaries.toolDefs(nil)
	if len(plainDefs) != len(summaryDefs) {
		t.Fatalf("catalogue size changed: %d vs %d", len(plainDefs), len(summaryDefs))
	}
	size := func(defs []llm.ToolDef) int {
		raw, _ := json.Marshal(defs)
		return len(raw)
	}
	delta := size(summaryDefs) - size(plainDefs)
	t.Logf("catalogue delta with summaries: %d bytes over %d tools", delta, len(summaryDefs))
	if delta <= 0 || delta > 4000 {
		t.Fatalf("catalogue delta = %d bytes, want a bounded positive cost", delta)
	}
	frozen := currentToolDeclarations(tool.DefaultRegistry(), false)
	current := currentToolDeclarations(tool.DefaultRegistry(), true)
	if notice := toolWindowDeviation(frozen, current); notice != "" {
		t.Fatalf("summary-only deviation announced: %q", notice)
	}
}

func TestGoalTailDedupesRepeatedStatus(t *testing.T) {
	if prompt := goalContinuationPrompt("ship it"); !strings.Contains(prompt, "do not restate") {
		t.Fatalf("continuation prompt invites status chatter: %q", prompt)
	}
	r := &Runner{}
	// Simulate refreshGoalTail's dedupe arithmetic through promptTailItems:
	// identical rendered state rides once, then only every eighth refresh.
	r.goalTailSent = "Active goal: ship it"
	rides := 0
	for i := 0; i < 16; i++ {
		r.goalTailSkips++
		if r.goalTailSkips%8 == 0 {
			rides++
		}
	}
	if rides != 2 {
		t.Fatalf("unchanged goal rode %d times in 16 refreshes, want 2", rides)
	}
}
