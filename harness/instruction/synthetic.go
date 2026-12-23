package instruction

import "strings"

// syntheticUserTurnPrefixes are the harness's own user-shaped turns: the
// compaction checkpoint render, drained notes, corrective nudges, the budget
// yield, and the autonomous-goal continuation. They are not the operator's
// words, and a session that opened with one pinned that note as its
// "objective" for every fold after it.
//
// This is the one canonical list. Compaction's opening-message pin, the
// context builder's trim, and the directive scanner must agree on what is
// harness-written and what is the operator's, or a turn one consumer
// protects another one drops. Keep it in step with what the coordinator
// persists as RoleUser.
var syntheticUserTurnPrefixes = []string{
	"<memory>",
	// Legacy compaction wrapper, still present in older sessions.
	"<conversation-checkpoint>",
	"[system note]",
	"This conversation was just compacted",
	"[goal continuation]",
	// The earlier wording, still present in sessions recorded before the marker.
	"Continue working autonomously on the active goal",
	"Stop working and report now:",
	"Stop here and tell the user where things stand:",
	"Your previous response emitted a tool call as text",
	"Your previous response contained reasoning but no final answer",
	"That last turn did not include an answer for the user",
	// The refusal nudge opens with this sentence; the coordinator holds the
	// full text, the prefix is what every consumer matches on.
	"Before reporting that something cannot be done",
	"Do not conclude this cannot be done yet",
	// The soft-budget yield notice opens with this. A coordinator that
	// substitutes its own BudgetNotice text stays unrecognized here by
	// design until a consumer needs it.
	"You have used ",
	"You have spent a while on this",
}

// IsSyntheticUserTurn reports whether a RoleUser turn was written by the
// harness rather than the person.
func IsSyntheticUserTurn(text string) bool {
	t := strings.TrimSpace(text)
	for _, prefix := range syntheticUserTurnPrefixes {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

// TrimRecallBlock removes the <related-memory> and <recent-sessions>
// blocks the harness attaches inside a persisted user message ahead of
// the operator's words. The blocks must ride inside the message for the
// provider cache's sake, but every consumer that judges or records the
// operator's words wants the words, not the blocks attached ahead of
// them. Text without a block returns as is.
func TrimRecallBlock(text string) string {
	original := text
	for _, pair := range [][2]string{
		{"<related-memory>", "</related-memory>"},
		{"<recent-sessions>", "</recent-sessions>"},
	} {
		for {
			start := strings.Index(text, pair[0])
			if start < 0 {
				break
			}
			end := strings.Index(text[start:], pair[1])
			if end < 0 {
				break
			}
			text = text[:start] + " " + text[start+end+len(pair[1]):]
		}
	}
	if text == original {
		return text
	}
	return strings.TrimSpace(text)
}
