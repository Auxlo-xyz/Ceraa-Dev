package coordinator

import (
	"testing"

	"ceraa/harness/llm"
)

func TestPromptFingerprintsAttributeAPrefixReset(t *testing.T) {
	tools := []llm.ToolDef{{Name: "bash", Description: "run a command"}}
	base := []llm.Item{
		{Kind: "text", Role: llm.RoleSystem, Text: "system prompt"},
		{Kind: "text", Role: llm.RoleUser, Text: "first"},
	}
	_, first := promptFingerprints(tools, base, 0)
	if first != "" {
		t.Fatalf("a first request has no previous prefix, got %q", first)
	}
	firstHistory, _ := promptFingerprints(tools, base, 0)

	// An appended turn keeps the shared prefix byte for byte: the new
	// request's prefix hash equals the previous request's history hash.
	appended := append(append([]llm.Item(nil), base...), llm.Item{Kind: "text", Role: llm.RoleUser, Text: "second"})
	history, prefix := promptFingerprints(tools, appended, len(base))
	if prefix != firstHistory {
		t.Errorf("prefix hash = %q, want the previous history %q", prefix, firstHistory)
	}
	if history == firstHistory {
		t.Error("history hash did not change after an appended message")
	}

	// A rewritten earlier message changes the prefix too, which is what
	// separates our own reset from the provider evicting a cache.
	rewritten := append([]llm.Item(nil), appended...)
	rewritten[1].Text = "first, re-rendered"
	history2, prefix2 := promptFingerprints(tools, rewritten, len(base))
	if prefix2 == prefix || history2 == history {
		t.Error("a rewritten prefix message left the fingerprints unchanged")
	}

	// The tool catalogue is part of the prefix: a changed tool set is a
	// prefix change even when every message is identical.
	_, prefix3 := promptFingerprints([]llm.ToolDef{{Name: "bash", Description: "different"}}, base, len(base))
	if prefix3 == firstHistory {
		t.Error("a changed tool catalogue left the prefix hash unchanged")
	}

	// A prefix longer than the request (after a fold) is clamped, not dropped.
	if _, got := promptFingerprints(tools, base, 10); got == "" {
		t.Error("an oversized previous count produced no prefix hash")
	}
}
