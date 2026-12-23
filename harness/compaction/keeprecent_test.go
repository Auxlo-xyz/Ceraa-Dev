package compaction

import (
	"fmt"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// The retained tail is a fixed 25k-token budget of newest whole steps.
func TestDefaultKeepTokensIs25k(t *testing.T) {
	if DefaultKeepTokens != 25000 {
		t.Fatalf("DefaultKeepTokens = %d, want 25000", DefaultKeepTokens)
	}
	if got := DefaultSettings().Keep.Tokens; got != 25000 {
		t.Fatalf("DefaultSettings keep = %d, want 25000", got)
	}
}

// A marathon turn is one user opener plus many assistant/tool steps. The
// tail walk cuts inside it: older steps fold, newest steps stay verbatim,
// and no retained message is sliced.
func TestStepWalkCutsInsideGiantTurn(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "marathon opener"},
	}
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("call-%02d", i)
		messages = append(messages,
			sessionstore.Message{Role: llm.RoleAssistant, Content: "working",
				ToolCalls: []sessionstore.ToolCallRef{{ID: id, Name: "bash", Args: `{"command":"make"}`}}},
			sessionstore.Message{Role: llm.RoleTool, ToolCallID: id, ToolName: "bash",
				ToolResult: strings.Repeat("result body\n", 100)},
		)
	}
	// Budget share sized to keep roughly the newest three steps.
	head, recent := selectMessageUnits(messages, 0.16)
	if len(head) == 0 {
		t.Fatal("nothing folded; the marathon survived whole")
	}
	if len(recent) == 0 || len(recent) >= len(messages) {
		t.Fatalf("recent = %d messages, want a proper tail", len(recent))
	}
	// Tail opens on a whole step and every result keeps its call.
	if recent[0].Role != llm.RoleAssistant {
		t.Fatalf("tail opens with %q, want an assistant step", recent[0].Role)
	}
	calls := map[string]bool{}
	for _, m := range recent {
		for _, call := range m.AllToolCalls() {
			calls[call.ID] = true
		}
		if m.Role == llm.RoleTool && !calls[m.ToolCallID] {
			t.Fatalf("retained result %q lost its call", m.ToolCallID)
		}
		if m.Role == llm.RoleTool && m.ToolResult != strings.Repeat("result body\n", 100) {
			t.Fatal("a retained result was sliced")
		}
	}
	// Newest step is present verbatim.
	last := recent[len(recent)-1]
	if last.ToolCallID != "call-19" {
		t.Fatalf("newest retained result = %q, want call-19", last.ToolCallID)
	}
}

// Parallel calls in one assistant message keep all their results in the
// same step: the pair set is kept or folded together.
func TestStepWalkKeepsParallelResultsTogether(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: strings.Repeat("old ", 500)},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{
			{ID: "p1", Name: "read", Args: `{}`},
			{ID: "p2", Name: "read", Args: `{}`},
		}},
		{Role: llm.RoleTool, ToolCallID: "p1", ToolName: "read", ToolResult: "one"},
		{Role: llm.RoleTool, ToolCallID: "p2", ToolName: "read", ToolResult: "two"},
	}
	_, recent := selectMessageUnits(messages, 0.02)
	if len(recent) != 3 {
		t.Fatalf("recent = %d messages, want call plus both results", len(recent))
	}
	if recent[1].ToolCallID != "p1" || recent[2].ToolCallID != "p2" {
		t.Fatalf("parallel results split: %+v", recent)
	}
}

// One step bigger than the whole budget cannot bypass the hard cap:
// its oversized result is replaced whole by a plain stub saying how
// the call ended, the call stays verbatim, and the original is
// returned for archiving. Nothing is sliced, and the stub carries no
// call id or byte count for the reader to echo.
func TestStepWalkOversizedStepIsStubbedNotSliced(t *testing.T) {
	huge := strings.Repeat("x", 200000)
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "task"},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "big", Name: "bash", Args: `{}`}}},
		{Role: llm.RoleTool, ToolCallID: "big", ToolName: "bash", ToolResult: huge,
			ResultStatus: sessionstore.StatusCompleted},
	}
	head, recent, stubs := selectMessageUnitsWithStubs(messages, 2000, 2000)
	if len(head) != 1 {
		t.Fatalf("head = %d, want only the opener folded", len(head))
	}
	if len(recent) != 2 {
		t.Fatalf("recent = %d messages, want call plus stubbed result", len(recent))
	}
	if recent[0].AllToolCalls()[0].ID != "big" {
		t.Fatal("the call did not survive verbatim")
	}
	stub := recent[1].ToolResult
	if strings.Contains(stub, "xxxx") {
		t.Fatal("stub carries a slice of the original output")
	}
	for _, want := range []string{"That bash call finished", "archived", "exact text"} {
		if !strings.Contains(stub, want) {
			t.Fatalf("stub %q does not say %q", stub, want)
		}
	}
	for _, banned := range []string{"big", "200000", "byte", "tool outcome"} {
		if strings.Contains(stub, banned) {
			t.Fatalf("stub %q still carries %q", stub, banned)
		}
	}
	if recent[1].ResultStatus != sessionstore.StatusCompleted {
		t.Fatal("stub lost the recorded status")
	}
	if len(stubs) != 1 || stubs[0].original.ToolResult != huge {
		t.Fatal("original was not returned whole for archiving")
	}
	// Hard cap: retained byte weight fits the budget share.
	budget := 2000.0
	recentBytes := 0
	for _, m := range recent {
		recentBytes += storedBytes(m)
	}
	if float64(recentBytes) > budget {
		t.Fatalf("recent weighs %d bytes, over the %.0f budget", recentBytes, budget)
	}
	// The candidate original is not mutated by stubbing.
	if messages[2].ToolResult != huge {
		t.Fatal("stubbing mutated the candidate message")
	}
}

// A newest step that still exceeds the budget after stubbing (oversized
// call arguments, no result to stub) folds whole instead of bypassing
// the cap, so the summary writer sees it.
func TestStepWalkOversizedArgumentsFoldWhole(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "task"},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{
			{ID: "write1", Name: "write", Args: strings.Repeat("y", 200000)}}},
		{Role: llm.RoleTool, ToolCallID: "write1", ToolName: "write", ToolResult: "ok"},
	}
	head, recent := selectMessageUnits(messages, 0.01)
	if len(recent) != 0 {
		t.Fatalf("recent = %d messages, want the oversized step folded whole", len(recent))
	}
	if len(head) != 3 {
		t.Fatalf("head = %d messages, want opener plus the whole step", len(head))
	}
}

// A steering user message between a call and its result must not orphan
// the result: the boundary snaps back to the step that declared the call.
func TestStepWalkSteeringBetweenCallAndResultSnapsBack(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: strings.Repeat("old ", 1000)},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "s1", Name: "bash", Args: `{}`}}},
		{Role: llm.RoleUser, Content: "steer"},
		{Role: llm.RoleTool, ToolCallID: "s1", ToolName: "bash", ToolResult: "done"},
	}
	_, recent := selectMessageUnits(messages, 0.01)
	foundCall := false
	for _, m := range recent {
		for _, call := range m.AllToolCalls() {
			if call.ID == "s1" {
				foundCall = true
			}
		}
	}
	if !foundCall {
		t.Fatalf("tail kept the result without its call: %+v", recent)
	}
}

// Stored reasoning details are not weighed: on the gateway path behind
// the cannot-carry failure the provider counted none of them. Reasoning
// text is weighed like content.
func TestStoredBytesExcludesReasoningDetails(t *testing.T) {
	m := sessionstore.Message{
		Role:             llm.RoleUser,
		Content:          strings.Repeat("x", 400),
		Reasoning:        strings.Repeat("r", 40000),
		ReasoningDetails: []byte(`[{"text":"yyyy"}]`),
	}
	if got := storedBytes(m); got != 40400 {
		t.Fatalf("storedBytes = %d, want 40400 (content plus reasoning text, no details)", got)
	}
}

// With no head to summarize, an oversized newest step still cannot
// bypass the cap: the stub applies in place, no checkpoint is written,
// and the original output archives in the memory store.
func TestStubOnlyFoldArchivesOriginal(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	huge := strings.Repeat("z", 200000)
	sess := &sessionstore.Session{ID: id, Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "big", Name: "bash", Args: `{}`}}},
		{Role: llm.RoleTool, ToolCallID: "big", ToolName: "bash", ToolResult: huge,
			ResultStatus: sessionstore.StatusFailed},
	}}
	_, _, stubs := selectMessageUnitsWithStubs(sess.Messages, 2000, 2000)
	if len(stubs) != 1 {
		t.Fatalf("stubs = %d, want 1", len(stubs))
	}
	ok, err := c.applyStubOnlyFold(sess, stubs, "")
	if err != nil || !ok {
		t.Fatalf("stub-only fold ok=%v err=%v", ok, err)
	}
	if strings.Contains(sess.Messages[1].ToolResult, "zzzz") {
		t.Fatal("live tail still carries the oversized output")
	}
	if !strings.Contains(sess.Messages[1].ToolResult, "failed") {
		t.Fatalf("stub lost the failure status: %q", sess.Messages[1].ToolResult)
	}
	for _, m := range sess.Messages {
		if m.Compaction != nil {
			t.Fatal("stub-only fold wrote a checkpoint")
		}
	}
	got, exists, err := ReadMemory(dir, id)
	if err != nil || !exists || len(got.Entries) != 1 {
		t.Fatalf("archive read exists=%v entries=%d err=%v", exists, len(got.Entries), err)
	}
	if len(got.Entries[0].Stubbed) != 1 || got.Entries[0].Stubbed[0].ToolResult != huge {
		t.Fatal("original output was not archived whole")
	}
}
