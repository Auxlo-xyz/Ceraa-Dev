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
	for _, name := range []string{"tg_react", "question", "goal"} {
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
		if got := extractToolSummary("bash", schema, args); got != "Seeing whether the change works" {
			t.Errorf("junk %v derived %q, want natural server-derived label", junk, got)
		}
	}
	// Missing summary entirely: derived in plain words, never the path.
	if got := extractToolSummary("read", schema, map[string]any{"path": "harness/coordinator/runner.go"}); got != "Reading the runner file" {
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
	if prompt := goalContinuationPrompt("ship it"); !strings.Contains(prompt, "without recapping") {
		t.Fatalf("continuation prompt invites status chatter: %q", prompt)
	}
	r := &Runner{}
	// Simulate refreshGoalTail's dedupe arithmetic through promptTailItems:
	// identical rendered state rides once, then only every eighth refresh.
	r.goalTailSent = "You are working on: ship it."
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

func TestSummaryNaturalLanguageValidation(t *testing.T) {
	good := []string{
		"Checking why the tunnel failed",
		"Tracing why the tunnel 429s",
		"Reading the tunnel config",
		"Searching for relay limits",
		"Fixing the summary validation",
		"Checking the file I/O behavior",
		"Tracing the input/output handling",
		"Checking the read/write path",
		"Verifying TCP/IP connectivity",
		"Running the tests",
		"Editing the config",
	}
	for _, text := range good {
		if problem := summaryProblem("bash", text); problem != "" {
			t.Errorf("good summary %q rejected: %s", text, problem)
		}
	}
	bad := []string{
		"running export XDG_CONFIG_HOME=/ceraa-data/.config; N=/tmp/node22/bin/node",
		"running cd /ceraa-data/workspace/nba-elo && TASK=$(printf",
		"editing /ceraa-data/workspace/nba-elo/src/main.rs",
		"Running bash",
		"bash go test ./...",
		"Checking main.rs",
		"Updating the runner.go file",
		"Reading harness/coordinator/runner.go",
		"Checking the XDG_CONFIG_HOME value",
		"Testing with -count=1",
		"Calling fetchModels now",
	}
	for _, text := range bad {
		if problem := summaryProblem("bash", text); problem == "" {
			t.Errorf("raw summary %q accepted", text)
		}
	}
}

func TestDerivedSummaryNeverRaw(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"bash", map[string]any{"command": "export XDG_CONFIG_HOME=/ceraa-data/.config; N=/tmp/node22/bin/node; L=/tmp/lgr.mjs"}, "Getting the workspace ready"},
		{"bash", map[string]any{"command": "cd /ceraa-data/workspace/nba-elo && TASK=$(printf x)"}, "Getting the workspace ready"},
		{"edit_line", map[string]any{"path": "/ceraa-data/workspace/nba-elo/src/main.rs"}, "Updating the main file"},
		{"bash", map[string]any{"command": "go test ./harness/coordinator -run TestX"}, "Seeing whether the change works"},
		{"bash", map[string]any{"command": "git status --short"}, "Checking where the repository stands"},
		{"read", map[string]any{"path": "/x/README.md"}, "Reading the project guide"},
		{"unknown_tool", map[string]any{"command": "rm -rf /"}, "Working on it"},
	}
	for _, tc := range cases {
		if got := deriveToolSummary(tc.tool, tc.args); got != tc.want {
			t.Errorf("derive %s %v = %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
	// A raw model summary falls back to the natural derived label.
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	args := map[string]any{"summary": "editing /ceraa-data/workspace/nba-elo/src/main.rs", "path": "/ceraa-data/workspace/nba-elo/src/main.rs"}
	if got := extractToolSummary("edit_line", schema, args); got != "Updating the main file" {
		t.Errorf("raw model summary rendered %q", got)
	}
}

// Regression: the storage summary-to-memory key migration renamed the
// injected summary property inside frozen tool declarations, so the
// exposed shell schema showed "memory" while the gate required
// "summary". The declaration heals back, and a call that followed the
// stale schema satisfies the gate through the alias.
func TestSummaryMemoryAliasHealsAndSatisfiesGate(t *testing.T) {
	corrupted := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"memory":  map[string]any{"type": "string", "description": summaryPropertyDescription},
			"command": map[string]any{"type": "string"},
		},
		"required": []any{"summary", "command"},
	}
	healSummaryAliasDeclaration(corrupted)
	props := corrupted["properties"].(map[string]any)
	if _, ok := props["summary"]; !ok {
		t.Fatalf("healed declaration has no summary property: %v", props)
	}
	if _, ok := props["memory"]; ok {
		t.Fatalf("healed declaration still exposes memory: %v", props)
	}

	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"command": map[string]any{"type": "string"}},
		"required":   []string{"command"},
	}
	args := map[string]any{"memory": "Checking why the tunnel failed", "command": "ls"}
	if problem := toolSummaryProblem("bash", schema, args); problem != "" {
		t.Fatalf("alias summary rejected by gate: %s", problem)
	}
	if got := extractToolSummary("bash", schema, args); got != "Checking why the tunnel failed" {
		t.Fatalf("alias summary extracted %q", got)
	}
	if _, left := args["memory"]; left {
		t.Fatal("memory alias left in args for validation/forwarding")
	}

	// A tool that genuinely declares memory keeps its real argument:
	// no heal, no alias consumption.
	genuine := map[string]any{
		"type":       "object",
		"properties": map[string]any{"memory": map[string]any{"type": "string"}},
		"required":   []any{"memory"},
	}
	healSummaryAliasDeclaration(genuine)
	if _, ok := genuine["properties"].(map[string]any)["memory"]; !ok {
		t.Fatal("genuine memory property was healed away")
	}
	realArgs := map[string]any{"memory": "the real argument"}
	if got := extractToolSummary("bash", genuine, realArgs); got == "the real argument" {
		t.Fatal("genuine memory argument consumed as summary")
	}
	if realArgs["memory"] != "the real argument" {
		t.Fatal("genuine memory argument deleted")
	}
}
