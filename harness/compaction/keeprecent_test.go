package compaction

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// fatHistory builds a candidate list whose weight sits in three fat tool
// results at the new end, with one-liners everywhere else. That is the shape
// that let the count rule pin a context: the newest share by count held every
// fat result while a crowd of one-liners folded.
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

func tokenWeight(m sessionstore.Message) int { return estimateMessage(m, false) }

// The token guard folds the fat results. A kept suffix that carries 40% of
// the total weight stops two heavies in, so the third heavy folds together
// with the one-liners. The count rule would have kept six messages by age and
// folded only the seven lightest, leaving every fat result in place.
func TestSplitFoldRangeKeepsByTokenWeight(t *testing.T) {
	candidate := fatHistory()
	head := candidate[:11]
	fold, rest := splitFoldRange(head, candidate, tokenWeight)
	if len(fold) != 11 {
		t.Fatalf("fold left %d of the head unfolded, want all 11 (the count rule folds 7)", len(fold))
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

// With even weights the token guard keeps the same share the count rule
// kept, so nothing regresses for uniform history.
func TestSplitFoldRangeUniformMatchesCount(t *testing.T) {
	var candidate []sessionstore.Message
	for i := 0; i < 20; i++ {
		candidate = append(candidate, sessionstore.Message{Role: llm.RoleUser, Content: strings.Repeat("x", 400)})
	}
	head := candidate[:17]
	fold, _ := splitFoldRange(head, candidate, tokenWeight)
	if len(fold) != 12 {
		t.Fatalf("uniform weights changed the share: fold %d, want 12", len(fold))
	}
}

// No weight function falls back to the old share-by-count arithmetic.
func TestSplitFoldRangeNilWeightFallsBackToCount(t *testing.T) {
	var candidate []sessionstore.Message
	for i := 0; i < 10; i++ {
		candidate = append(candidate, sessionstore.Message{Role: llm.RoleUser, Content: strings.Repeat("x", 400)})
	}
	head := candidate[:8]
	fold, _ := splitFoldRange(head, candidate, nil)
	if len(fold) != 6 {
		t.Fatalf("nil-weight fallback fold = %d, want 6", len(fold))
	}
}

// The keep-recent guard runs on the Compactor's own weight: the message
// estimator with the session's replayReasoning setting.
func TestMessageWeightMatchesEstimateMessage(t *testing.T) {
	m := sessionstore.Message{Role: llm.RoleUser, Content: strings.Repeat("x", 400)}
	c := &Compactor{Settings: DefaultSettings()}
	if got, want := c.messageWeight(m), estimateMessage(m, c.replaysReasoning()); got != want {
		t.Fatalf("messageWeight = %d, want %d", got, want)
	}
}
