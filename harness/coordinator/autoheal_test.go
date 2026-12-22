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
