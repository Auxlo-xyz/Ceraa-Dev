package instruction

import "testing"

// The canonical synthetic list is what compaction's pin, the builder's trim
// and the directive scanner all agree on: every harness-written user-shaped
// turn is flagged, and the operator's own words never are.
func TestIsSyntheticUserTurn(t *testing.T) {
	synthetic := []string{
		"<conversation-checkpoint>\n<memory>fold</memory>\n</conversation-checkpoint>",
		"[system note] compaction happened",
		"Continue working autonomously on the active goal. Make progress",
		"Stop working and report now: the window is closing",
		"Your previous response emitted a tool call as text",
		"Your previous response contained reasoning but no final answer",
		"Before reporting that something cannot be done, investigate whether a web search, the tools you already have, or a simpler and more efficient approach can solve the user's exact task.\n\nNow continue working autonomously on the user's task.",
		"You have used 42 requests in this run (soft budget: 40). Wrap up now: finish the current step and give your final report.",
	}
	for _, text := range synthetic {
		if !IsSyntheticUserTurn(text) {
			t.Errorf("not flagged synthetic: %.40q", text)
		}
	}
	real := []string{
		"always build locally, never through CI",
		"hey what did you find?",
		"",
	}
	for _, text := range real {
		if IsSyntheticUserTurn(text) {
			t.Errorf("flagged synthetic: %q", text)
		}
	}
}

func TestTrimRecallBlock(t *testing.T) {
	wrapped := "<related-memory>\n- earlier work on the parser\n</related-memory>\n\nnever push without a test run"
	if got := TrimRecallBlock(wrapped); got != "never push without a test run" {
		t.Fatalf("TrimRecallBlock = %q", got)
	}
	if got := TrimRecallBlock("plain text"); got != "plain text" {
		t.Fatalf("plain text changed: %q", got)
	}
}

// A recall block rides inside the persisted user message ahead of the
// operator's words; the vocabulary judges the words, not the block.
func TestIsImperativeThroughRecallBlock(t *testing.T) {
	if !IsImperative("<related-memory>\n- earlier work on the parser\n</related-memory>\n\nNever push without a test run") {
		t.Fatal("a directive behind a recall block was missed")
	}
	if IsImperative("<related-memory>\n- earlier work on the parser\n</related-memory>\n\nhey what did you find?") {
		t.Fatal("chat behind a recall block was captured")
	}
}

// Standing rules arrive as bullets and numbered lines as often as prose, and
// it is the marker, not the rule, that defeats a prefix match.
func TestIsImperativeListMarkers(t *testing.T) {
	yes := []string{
		"- always push after tests",
		"1. never deploy on Friday",
		"house rules:\n- always run the gate\n- never push without a test",
		"* avoid editing the same file twice",
	}
	for _, text := range yes {
		if !IsImperative(text) {
			t.Errorf("missed: %q", text)
		}
	}
	no := []string{
		"- looks good to me",
		"the build is red again",
		"2. ship it today please",
	}
	for _, text := range no {
		if IsImperative(text) {
			t.Errorf("captured: %q", text)
		}
	}
}

// Sentence-level judgment: a directive buried mid-line still counts, and chat
// without a marker still does not.
func TestIsImperativeSentenceScan(t *testing.T) {
	yes := []string{
		"Now follow this new directives\nThere must be no synthetic noise",
		"for this task, always run the gate",
		"there must be no synthetic noise",
	}
	for _, text := range yes {
		if !IsImperative(text) {
			t.Errorf("missed: %q", text)
		}
	}
	no := []string{
		"the build is red again, look at these logs",
	}
	for _, text := range no {
		if IsImperative(text) {
			t.Errorf("captured: %q", text)
		}
	}
}

// A bare rejection of the artifact in front of the conversation is not a
// standing rule; a message mixing the rejection with a rule still is.
func TestIsStandingDirectiveSkipsTransientRejection(t *testing.T) {
	if IsStandingDirective("No, don't use that. Go back to the Serena no tick version") {
		t.Fatal("a bare rejection was called a standing directive")
	}
	if !IsStandingDirective("No, don't use that; always keep the raw take") {
		t.Fatal("a rejection mixed with a rule was dropped")
	}
	if !IsStandingDirective("do not use my personal logins for tokens") {
		t.Fatal("a real rule was dropped")
	}
}

// The explicit-update phrases an override is detected by.
func TestIsOverrideInstruction(t *testing.T) {
	yes := []string{
		"I told you before, go ahead and apply it to the BONJ 2 audio",
		"Let's start afresh on the mastering",
		"follow this new directives",
	}
	for _, text := range yes {
		if !IsOverrideInstruction(text) {
			t.Errorf("missed: %q", text)
		}
	}
	if IsOverrideInstruction("hey what did you find?") {
		t.Error("chat was called an override")
	}
}
