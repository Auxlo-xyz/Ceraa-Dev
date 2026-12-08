package compaction

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// fatHistory builds a candidate list whose byte weight sits in three fat
// tool results at the new end, with one-liners everywhere else.
func fatHistory() []sessionstore.Message {
	var out []sessionstore.Message
	for i := 0; i < 10; i++ {
		out = append(out, sessionstore.Message{Role: llm.RoleUser, Content: strings.Repeat("x", 400)})
	}
	for i := 0; i < 3; i++ {
		out = append(out, sessionstore.Message{Role: llm.RoleUser, Content: strings.Repeat("y", 40000)})
	}
	return out
}

// The byte guard folds the fat results. A kept suffix that carries 40% of
// the total byte weight stops two heavies in, so the third heavy folds
// together with the one-liners.
func TestSplitFoldRangeKeepsByByteWeight(t *testing.T) {
	candidate := fatHistory()
	head := candidate[:11]
	fold, rest := splitFoldRange(head, candidate)
	if len(fold) != 11 {
		t.Fatalf("fold left %d of the head unfolded, want all 11", len(fold))
	}
	sawHeavy := false
	for _, m := range fold {
		if strings.HasPrefix(m.Content, "yyy") {
			sawHeavy = true
		}
	}
	if !sawHeavy {
		t.Fatal("no fat tool result folded")
	}
	if len(rest) != 0 {
		t.Fatalf("the middle should be empty here, got %d messages", len(rest))
	}
}

// With uniform weights the byte guard keeps the same share as before, so
// nothing regresses for uniform history.
func TestSplitFoldRangeUniformKeepsShare(t *testing.T) {
	var candidate []sessionstore.Message
	for i := 0; i < 20; i++ {
		candidate = append(candidate, sessionstore.Message{Role: llm.RoleUser, Content: strings.Repeat("x", 400)})
	}
	head := candidate[:17]
	fold, _ := splitFoldRange(head, candidate)
	if len(fold) != 12 {
		t.Fatalf("uniform weights changed the share: fold %d, want 12", len(fold))
	}
}

// A candidate with no byte weight has nothing to fold.
func TestSplitFoldRangeEmptyWeightsFoldNothing(t *testing.T) {
	var candidate []sessionstore.Message
	for i := 0; i < 10; i++ {
		candidate = append(candidate, sessionstore.Message{Role: llm.RoleUser})
	}
	head := candidate[:8]
	fold, _ := splitFoldRange(head, candidate)
	if len(fold) != 0 {
		t.Fatalf("empty weights folded %d messages, want 0", len(fold))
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
