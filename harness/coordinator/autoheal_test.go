package coordinator

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/tool"
)

func TestSalvageInvokeBuriedInProse(t *testing.T) {
	text := "Checking now.\n<function_calls><invoke name=\"read\"><parameter name=\"path\">main.go</parameter></invoke></function_calls>"
	s := salvagePseudoCall(text)
	if !s.found || s.ambiguous || !s.certain || s.call.Name != "read" {
		t.Fatalf("salvage = %+v", s)
	}
}

func TestSalvageDedupesRepeatedIdenticalCalls(t *testing.T) {
	block := `<tool_call>{"name":"read","arguments":{"path":"a.go"}}</tool_call>`
	s := salvagePseudoCall(strings.Repeat(block, 12))
	if !s.found || s.ambiguous {
		t.Fatalf("repeated identical calls should dedupe to one: %+v", s)
	}
}

func TestSalvageAmbiguousDistinctCallsRefused(t *testing.T) {
	text := `<tool_call>{"name":"read","arguments":{"path":"a.go"}}</tool_call><tool_call>{"name":"read","arguments":{"path":"b.go"}}</tool_call>`
	if s := salvagePseudoCall(text); !s.ambiguous {
		t.Fatalf("distinct calls must be ambiguous: %+v", s)
	}
}

func TestUncertainMutatingSalvageNeverExecutes(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry()}
	// Broken closing tag: repaired, therefore uncertain, and write mutates.
	s := salvagePseudoCall(`<tool_call>{"name":"write","arguments":{"path":"a.go","content":"x"}}</function>`)
	if !s.found || s.certain {
		t.Fatalf("expected uncertain salvage: %+v", s)
	}
	if _, ok := r.validateSalvage(s); ok {
		t.Fatal("uncertain mutating salvage must not validate")
	}
	// Same shape read-only may heal.
	s = salvagePseudoCall(`<tool_call>{"name":"read","arguments":{"path":"a.go"}}</function>`)
	if _, ok := r.validateSalvage(s); !ok {
		t.Fatal("uncertain read-only salvage should validate")
	}
	// Certain mutating salvage validates and still faces permission gates.
	s = salvagePseudoCall(`<function_calls><invoke name="write"><parameter name="path">a.go</parameter><parameter name="content">x</parameter></invoke></function_calls>`)
	if _, ok := r.validateSalvage(s); !ok {
		t.Fatal("certain mutating salvage should validate")
	}
}

func TestSchemaInvalidSalvageRefused(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry()}
	s := salvagePseudoCall(`<tool_call>{"name":"read","arguments":{"bogus":1}}</tool_call>`)
	if _, ok := r.validateSalvage(s); ok {
		t.Fatal("schema-invalid salvage must not validate")
	}
}

func TestDedupeStructuredCallsByFingerprint(t *testing.T) {
	calls := []llm.StreamedToolCall{
		{Name: "read", Arguments: `{"path":"a.go"}`},
		{Name: "read", Arguments: `{"path": "a.go"}`},
		{Name: "read", Arguments: `{"path":"b.go"}`},
	}
	if got := dedupeCalls(calls); len(got) != 2 {
		t.Fatalf("dedupe kept %d calls, want 2", len(got))
	}
}

// Cache pin: stripping applies only to the live turn before first persist.
// Already-persisted history is never rewritten retroactively; old pseudo
// noise leaves only at a fold epoch, so the cached prefix stays stable.
func TestStripPseudoNoiseOnlyLiveTurnHistoryUntouched(t *testing.T) {
	history := []string{
		"old answer <tool_call>{\"name\":\"read\"}</tool_call> kept verbatim",
		"second cached message",
	}
	before := strings.Join(history, "\x00")
	live := "Working. <function_calls><invoke name=\"read\"><parameter name=\"path\">a.go</parameter></invoke></function_calls></function>"
	if got := stripPseudoNoise(live); got != "Working." {
		t.Fatalf("stripped live turn = %q", got)
	}
	if strings.Join(history, "\x00") != before {
		t.Fatal("cached history was rewritten retroactively")
	}
}

func TestRawBatchArrayParsedValidatedReissuedNotExecuted(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry()}
	// Screenshot shape: head truncated mid-object, then complete writes.
	text := "...0\n}\n\"}}, {\"summary\": \"Adding fib\", \"tool\": \"write\", \"arguments\": {\"path\": \"fib.c\", \"content\": \"int main(void){return 0;}\"}}, {\"summary\": \"Adding primes\", \"tool\": \"write\", \"arguments\": {\"path\": \"primes.c\", \"content\": \"x\"}}]\n10 last"
	rb, ok := parseRawBatchArray(text)
	if !ok || len(rb.calls) != 2 {
		t.Fatalf("raw batch = %+v ok=%v", rb, ok)
	}
	validated, invalid := r.validateRawBatch(rb)
	if invalid != "" {
		t.Fatalf("valid batch refused at %s", invalid)
	}
	reissue := rawBatchReissue(validated)
	if !strings.Contains(reissue, "Send them again as one run_batch tool call") ||
		!strings.Contains(reissue, "none of them ran") ||
		!strings.Contains(reissue, `"tool":"write"`) ||
		!strings.Contains(reissue, "fib.c") {
		t.Fatalf("reissue missing payload or safety wording: %s", reissue)
	}
	// Strip is cache-safe: live turn only, raw array gone, prose kept.
	if got := stripRawBatch(text, rb); strings.Contains(got, "fib.c") || strings.Contains(got, "\"tool\"") {
		t.Fatalf("raw batch not stripped: %q", got)
	}
	if !containsPseudoCall(text) {
		t.Fatal("raw batch must enter the auto-heal path")
	}
}

func TestRawBatchDedupesAndRefusesInvalid(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry()}
	entry := `{"summary":"Reading","tool":"read","arguments":{"path":"a.go"}}`
	rb, ok := parseRawBatchArray("[" + entry + "," + entry + "," + entry + "]")
	if !ok || len(rb.calls) != 1 {
		t.Fatalf("repeated raw calls must dedupe to one: %+v", rb)
	}
	bad := `[{"summary":"Bad","tool":"write","arguments":{"bogus":1}},{"summary":"Ok","tool":"read","arguments":{"path":"a.go"}}]`
	rb, ok = parseRawBatchArray(bad)
	if !ok {
		t.Fatal("bad batch should still parse for the corrective re-ask")
	}
	if _, invalid := r.validateRawBatch(rb); invalid == "" {
		t.Fatal("schema-invalid raw batch call must refuse validation")
	}
	// A lone quoted JSON example in prose is not a batch.
	if _, ok := parseRawBatchArray(`Example: {"tool":"read","arguments":{"path":"a.go"}} done`); ok {
		t.Fatal("lone object without array shape must not parse as batch")
	}
}

// Live malformity shapes from the exported session: <function=name>
// blocks, pseudo text beside a structured call, and dozens of repeats
// deduping to a handful of distinct calls.
func TestSalvageFunctionEqualsShape(t *testing.T) {
	text := "Running it.\n<function=bash><parameter name=\"summary\">Checking</parameter><parameter name=\"command\">ls</parameter></function>"
	if !containsPseudoCall(text) {
		t.Fatal("<function= shape must enter the auto-heal path")
	}
	s := salvagePseudoCall(text)
	if !s.found || s.ambiguous || s.call.Name != "bash" {
		t.Fatalf("salvage = %+v", s)
	}
	if got := stripPseudoNoise(text); got != "Running it." {
		t.Fatalf("strip left parameter bodies behind: %q", got)
	}
}

func TestStripPseudoBesideStructuredCall(t *testing.T) {
	block := `<invoke name="edit"><parameter name="summary">Editing</parameter><parameter name="path">a.go</parameter><parameter name="old_text">x</parameter><parameter name="new_text">y</parameter></invoke>`
	text := "Applying now.\n" + strings.Repeat(block+"\n", 16) + "</function>"
	if got := stripPseudoNoise(text); got != "Applying now." {
		t.Fatalf("strip beside structured call = %q", got)
	}
	s := salvagePseudoCall(text)
	if !s.found || s.ambiguous || len(s.calls) != 1 {
		t.Fatalf("16 repeats must dedupe to one: %+v", s)
	}
}

func TestMultiCallSalvageReissuesAsRunBatch(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry()}
	edit := func(path string) string {
		return `<invoke name="edit"><parameter name="summary">Editing</parameter><parameter name="path">` + path + `</parameter><parameter name="old_text">x</parameter><parameter name="new_text">y</parameter></invoke>`
	}
	text := strings.Repeat(edit("a.go"), 5) + strings.Repeat(edit("b.go"), 3)
	s := salvagePseudoCall(text)
	if !s.found || !s.ambiguous || len(s.calls) != 2 {
		t.Fatalf("distinct calls must collect deduped: %+v", s)
	}
	validated, invalid := r.validateRawBatch(rawBatch{calls: s.calls})
	if invalid != "" {
		t.Fatalf("multi salvage refused at %s", invalid)
	}
	reissue := rawBatchReissue(validated)
	if !strings.Contains(reissue, "Send them again as one run_batch tool call") ||
		!strings.Contains(reissue, "none of them ran") ||
		!strings.Contains(reissue, "a.go") || !strings.Contains(reissue, "b.go") {
		t.Fatalf("reissue missing payload or safety wording: %s", reissue)
	}
}

func TestCollapseRepeatedProseExtremeOnly(t *testing.T) {
	line := "Checking the benchmark results against the baseline now."
	extreme := strings.Repeat(line+"\n", 45) + "Done checking."
	collapsed, ok := collapseRepeatedProse(extreme)
	if !ok || strings.Count(collapsed, line) != 1 || !strings.Contains(collapsed, "Done checking.") {
		t.Fatalf("extreme repetition not collapsed: ok=%v %q", ok, collapsed)
	}
	ordinary := strings.Repeat(line+"\n", 3) + "Done checking."
	if got, ok := collapseRepeatedProse(ordinary); ok || got != ordinary {
		t.Fatalf("ordinary repetition must pass untouched: ok=%v", ok)
	}
}

func TestStreamPseudoFilterHidesRepeatedEditBlocks(t *testing.T) {
	block := "<invoke name=\"edit\">\n<parameter name=\"summary\">Recording</parameter>\n<parameter name=\"path\">/x/KNOWN_LIMITATIONS.md</parameter>\n</invoke>\n"
	f := &streamPseudoFilter{}
	got := f.feed("Applying now.\n" + block + block + block)
	got += f.feed("Done soon.")
	if strings.Contains(got, "invoke") || strings.Contains(got, "KNOWN_LIMITATIONS") {
		t.Fatalf("pseudo text reached preview: %q", got)
	}
	if !strings.Contains(got, "Applying now.") || !strings.Contains(got, "Done soon.") {
		t.Fatalf("prose lost: %q", got)
	}
}

func TestStreamPseudoFilterSplitMarkerAcrossChunks(t *testing.T) {
	f := &streamPseudoFilter{}
	got := f.feed("Working <inv")
	got += f.feed("oke name=\"bash\"><parameter name=\"command\">ls</parameter></inv")
	got += f.feed("oke> still working")
	if strings.Contains(got, "invoke") || strings.Contains(got, "ls</") {
		t.Fatalf("split marker leaked: %q", got)
	}
	if got != "Working  still working" {
		t.Fatalf("got %q", got)
	}
}

// SQML shape seen live: <|SQML| calls> wrapper, invoke and parameter
// tags with a string="true" type attribute, and stray closing tags
// when the head of the block was cut off.
func TestSalvageSQMLShape(t *testing.T) {
	r := &Runner{reg: tool.DefaultRegistry()}
	text := "Checking constants.\n<|SQML| calls> <|SQML| invoke name=\"bash\">" +
		"<|SQML| parameter name=\"summary\" string=\"true\">Checking</|SQML| parameter>" +
		"<|SQML| parameter name=\"command\" string=\"true\">123</|SQML| parameter>" +
		"</|SQML| invoke> </|SQML| calls>"
	if !containsPseudoCall(text) {
		t.Fatal("SQML shape must enter the auto-heal path")
	}
	s := salvagePseudoCall(text)
	if !s.found || s.ambiguous || !s.certain || s.call.Name != "bash" {
		t.Fatalf("salvage = %+v", s)
	}
	// string="true" keeps the value a string, not a JSON number.
	if !strings.Contains(s.call.Arguments, `"command":"123"`) {
		t.Fatalf("string-typed parameter coerced: %s", s.call.Arguments)
	}
	if _, ok := r.validateSalvage(s); !ok {
		t.Fatal("certain SQML salvage should validate")
	}
	if got := stripPseudoNoise(text); got != "Checking constants." {
		t.Fatalf("strip left SQML bodies behind: %q", got)
	}
	// The live fragment shape: head cut off, stray closers, one
	// parameter. Nothing salvages, everything strips, prose stays.
	fragment := "Continuing with item 3.\n</|SQML| parameter> <|SQML| parameter name=\"task\" string=\"true\">skip</|SQML| parameter> </|SQML| invoke> </|SQML| calls>"
	if got := stripPseudoNoise(fragment); got != "Continuing with item 3." {
		t.Fatalf("fragment strip = %q", got)
	}
	// Unclosed SQML invoke is uncertain: mutating never executes.
	s = salvagePseudoCall(`<|SQML| invoke name="write"><|SQML| parameter name="path" string="true">a.go</|SQML| parameter><|SQML| parameter name="content" string="true">x</|SQML| parameter>`)
	if !s.found || s.certain {
		t.Fatalf("expected uncertain SQML salvage: %+v", s)
	}
	if _, ok := r.validateSalvage(s); ok {
		t.Fatal("uncertain mutating SQML salvage must not validate")
	}
}

func TestStreamPseudoFilterSQML(t *testing.T) {
	f := &streamPseudoFilter{}
	got := f.feed("Continuing with item 3.\n</|SQML| parameter> <|SQML| parameter name=\"task\" string=\"true\">skip</|SQML| parameter> </|SQML| invoke> </|SQML| calls>")
	if strings.Contains(got, "SQML") || strings.Contains(got, "skip") {
		t.Fatalf("SQML fragment reached preview: %q", got)
	}
	if !strings.Contains(got, "Continuing with item 3.") {
		t.Fatalf("prose lost: %q", got)
	}
	// Whole block, marker split across chunks.
	g := &streamPseudoFilter{}
	got = g.feed("Working <|SQ")
	got += g.feed("ML| calls> <|SQML| invoke name=\"bash\"><|SQML| parameter name=\"command\" string=\"true\">ls</|SQML| parameter></|SQML| invoke> </|SQML| calls> still working")
	if strings.Contains(got, "SQML") || strings.Contains(got, "ls</") {
		t.Fatalf("split SQML marker leaked: %q", got)
	}
	if got != "Working  still working" {
		t.Fatalf("got %q", got)
	}
}

func TestStreamPseudoFilterRawBatchAndPlainText(t *testing.T) {
	f := &streamPseudoFilter{}
	if got := f.feed("Checking the store. <notatag> fine"); got != "Checking the store. <notatag> fine" {
		t.Fatalf("plain text changed: %q", got)
	}
	g := &streamPseudoFilter{}
	got := g.feed("Writing files. [{\"summary\":\"x\",\"tool\":\"write\",\"arguments\":{}}]")
	if got != "Writing files. " {
		t.Fatalf("raw batch leaked: %q", got)
	}
}
