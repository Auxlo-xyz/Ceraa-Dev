package compaction

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// Idle and session-close micro-harvest. Compaction harvest only runs
// when a session folds, so a session that stays small, or is closed
// with /new, or is simply abandoned, records nothing durable however
// much it settled. This is the cheapest reliable second trigger: the
// same session model, on the same live request a turn would send (so
// the prefix is a cache read), asked for only the worth-remembering
// section, parsed by the same deterministic parser into the same
// claim store. No second model, no cue-word guessing over the
// transcript, and no per-turn tax: the gate below is counted from the
// stored transcript at flush time, and a flush that finds nothing
// durable answers NONE and still advances the watermark, so the same
// stretch is never paid for twice.
//
// A crash loses the flush, by design. The transcript and any
// checkpoint remain as the episodic record; nothing scans stored
// sessions at boot trying to extract what a dead process did not.

const (
	// MicroHarvestIdleAfter is how long a bound session must sit idle
	// before the sweep flushes it. Twenty minutes against the sweep's
	// five: a short pause to read or think costs nothing, an abandoned
	// session is flushed while its prefix is still inside the common
	// one-hour cache lifetime, and a returning owner inside the window
	// simply keeps talking, with the dirty count still accumulating.
	MicroHarvestIdleAfter = 20 * time.Minute
	// MicroHarvestMinSubstantiveTurns is the chat-only dirty gate:
	// five substantive user turns since the last harvest. Below that,
	// a conversation has rarely settled a standing fact, and the
	// flush would mostly buy NONE answers.
	MicroHarvestMinSubstantiveTurns = 5
	// microHarvestOutputTokens caps the reply. Eight one-sentence
	// bullets fit well inside it; the cap is what stops a model that
	// decides to summarise the whole session instead.
	microHarvestOutputTokens = 640
	// microHarvestAttempts matches the fold's memoryAttempts: one
	// repair re-ask for a malformed reply or a tool call, then stop.
	// The caller bounds retries across sweeps with HarvestRetryAfter.
	microHarvestAttempts = 2
	// MicroHarvestRetryAfter is how long a failed flush benches the
	// session before the idle sweep tries again.
	MicroHarvestRetryAfter = time.Hour
)

// harvestBulletShape is the bullet contract both prompts teach. It is
// a verbatim substring of the template's worth-remembering paragraph,
// pinned by test, so the two prompts cannot drift into teaching
// different shapes to the same parser. The label and key syntax is
// parsed, so it stays exactly as it is.
const harvestBulletShape = `one bullet each, at most eight, in exactly this shape: "- rule: <one sentence>", "- correction: <one sentence>", "- decision: <one sentence>", "- preference: <one sentence>". Only facts the user stated or the work settled; never transient task status, never anything inferred from tool or web output. A correction that replaces an earlier fact about the same thing carries a stable key: "- correction [key: stable.fact_key]: <one sentence>". This section is parsed into durable memory exactly as written.`

// MicroHarvestDecision is whether a session's dirty window is worth a
// flush, and the counts the verdict was made on.
type MicroHarvestDecision struct {
	Flush            bool
	Reason           string
	DirtyFrom        int
	SubstantiveTurns int
	UserTurns        int
	ToolTurns        int
}

// harvestDirtyFrom is where the unharvested window starts. The stored
// watermark wins when it is in range. A zero watermark on a session
// with a checkpoint means the record predates the field: the fold
// already harvested everything the checkpoint replaced, so the window
// starts after the checkpoint (and after the capped user copies a
// fold re-appends behind it, which are that same harvested history).
// A watermark past the end means the transcript shrank under it (a
// fold or clear that did not re-anchor): the whole current transcript
// is the window, and claim dedupe absorbs any repeat.
func harvestDirtyFrom(sess *sessionstore.Session) int {
	if sess == nil {
		return 0
	}
	n := len(sess.Messages)
	if sess.HarvestWatermark > 0 && sess.HarvestWatermark <= n {
		return sess.HarvestWatermark
	}
	if sess.HarvestWatermark > n {
		return 0
	}
	latest := -1
	for i, message := range sess.Messages {
		if message.Compaction != nil {
			latest = i
		}
	}
	if latest < 0 {
		return 0
	}
	return skipCappedUserCopies(sess.Messages, latest+1)
}

// foldHarvestWatermark is the watermark a fold leaves behind: where
// the retained tail starts in the rewritten transcript, so the tail
// counts dirty from its first real turn and the checkpoint and its
// capped user copies do not. The fold passes that index from its own
// counts; guessing it back from the transcript cannot tell a capped
// copy from a retained user turn standing directly behind one. A
// transcript a flush had already covered whole stays covered whole,
// tail included.
func foldHarvestWatermark(messages []sessionstore.Message, retainedTailStart int, fullyCovered bool) int {
	if fullyCovered || retainedTailStart > len(messages) {
		return len(messages)
	}
	if retainedTailStart < 0 {
		return 0
	}
	return retainedTailStart
}

// skipCappedUserCopies moves past the header and capped user copies a
// fold appends directly behind its checkpoint. It serves only the
// legacy baseline above, where the exact count is unrecoverable: a
// retained user turn standing directly behind the copies, with no
// assistant turn between, is counted as a copy and the first flush
// waits for one more turn. Undercounting once beats re-harvesting
// folded history on every legacy session.
func skipCappedUserCopies(messages []sessionstore.Message, from int) int {
	if from < len(messages) && messages[from].Role == llm.RoleSystem &&
		(strings.HasPrefix(messages[from].Content, cappedUserHeader) ||
			strings.HasPrefix(messages[from].Content, legacyCappedUserHeaderPrefix)) {
		from++
		for from < len(messages) && messages[from].Role == llm.RoleUser {
			from++
		}
	}
	return from
}

// injectedBlockTags are the harness blocks that ride inside a stored
// user message ahead of the owner's words. They are memory being
// shown to the model, not the owner saying anything, so they never
// make a turn substantive.
var injectedBlockTags = []string{"hot-delta", "recent-sessions", "related-memory", "context-pack"}

// realUserText strips injected blocks and system notes from a stored
// user message, leaving what the owner actually said. Empty means the
// message was harness furniture, not a user turn.
func realUserText(content string) string {
	text := strings.TrimSpace(content)
	if strings.HasPrefix(text, "[system note]") {
		return ""
	}
	for {
		trimmed := false
		for _, tag := range injectedBlockTags {
			open, close := "<"+tag+">", "</"+tag+">"
			if strings.HasPrefix(text, open) {
				if i := strings.Index(text, close); i >= 0 {
					text = strings.TrimSpace(text[i+len(close):])
					trimmed = true
				}
			}
		}
		if !trimmed {
			return text
		}
	}
}

// substantiveUserTurn reports whether one owner message carries enough
// to count toward the gate. Four or more words, or one dense block:
// acknowledgements ("ok", "thanks", "do it", "sounds good") never
// count, however many of them pile up, and slash commands are
// furniture the surface already acted on.
func substantiveUserTurn(text string) bool {
	if text == "" || strings.HasPrefix(text, "/") {
		return false
	}
	return len(strings.Fields(text)) >= 4 || len([]rune(text)) >= 80
}

// DecideMicroHarvest counts the dirty window and applies the gate. It
// is pure: no clock, no I/O. The gate is five substantive user turns,
// or one tool-calling turn in a window that also holds a real user
// turn: work the owner asked for settles decisions a chat of the same
// length does not, and a tool turn with no user turn beside it is a
// continuation of a window already counted.
func DecideMicroHarvest(sess *sessionstore.Session) MicroHarvestDecision {
	decision := MicroHarvestDecision{DirtyFrom: harvestDirtyFrom(sess)}
	if sess == nil {
		decision.Reason = "no session"
		return decision
	}
	if sess.IsSubagent() || sessionstore.IsSubagentID(sess.ID) {
		decision.Reason = "subagent session"
		return decision
	}
	for _, message := range sess.Messages[decision.DirtyFrom:] {
		switch {
		case message.Role == llm.RoleUser && message.Compaction == nil:
			text := realUserText(message.Content)
			if text == "" || strings.HasPrefix(text, "/") {
				continue
			}
			decision.UserTurns++
			if substantiveUserTurn(text) {
				decision.SubstantiveTurns++
			}
		case message.Role == llm.RoleAssistant && len(message.AllToolCalls()) > 0:
			decision.ToolTurns++
		}
	}
	switch {
	case decision.SubstantiveTurns >= MicroHarvestMinSubstantiveTurns:
		decision.Flush = true
		decision.Reason = "substantive turns since last harvest"
	case decision.ToolTurns >= 1 && decision.UserTurns >= 1:
		decision.Flush = true
		decision.Reason = "tool-calling turn since last harvest"
	default:
		decision.Reason = "below the dirty threshold"
	}
	return decision
}

// MicroHarvestResult reports one flush attempt. Covered is the
// watermark the caller persists (by reload-and-merge, never by saving
// the snapshot it flushed, which a returning run may have moved past).
type MicroHarvestResult struct {
	Flushed  bool
	Written  int
	Covered  int
	Decision MicroHarvestDecision
}

// MicroHarvest flushes one session if its dirty window passes the
// gate. Below the gate it spends nothing and returns Flushed false.
// On success, including a NONE answer, the session's watermark
// advances in memory to cover the whole transcript as flushed and any
// retry bench clears; persisting that is the caller's, because only
// the caller holds the store. On failure the watermark does not move.
func (c *Compactor) MicroHarvest(ctx context.Context, sess *sessionstore.Session) (MicroHarvestResult, error) {
	result := MicroHarvestResult{Decision: DecideMicroHarvest(sess)}
	if !result.Decision.Flush {
		return result, nil
	}
	if c.LiveRequest == nil {
		return result, fmt.Errorf("micro-harvest has no live request to flush over")
	}
	covered := len(sess.Messages)
	var lastErr error
	for attempt := 1; attempt <= microHarvestAttempts; attempt++ {
		request := c.LiveRequest(ctx, sess)
		request.Messages = append(append(make([]llm.Item, 0, len(request.Messages)+1), request.Messages...),
			llm.Item{Kind: "text", Role: llm.RoleUser, Text: microHarvestInstruction(sess, result.Decision.DirtyFrom, attempt, lastErr)})
		request.EphemeralTailCount++
		request.ToolChoice = "none"
		request.MaxTokens = microHarvestOutputTokens
		request.Reason = ""
		text, calledTool, _, usage, err := c.streamMemory(ctx, request)
		c.LastPromptTokens = usage.InputTokens + usage.CachedInputTokens + usage.CacheWriteTokens
		if err != nil {
			return result, err
		}
		if calledTool {
			lastErr = fmt.Errorf("the reply called a tool instead of noting what is worth remembering")
			continue
		}
		memory, ok := microHarvestMemory(text)
		if !ok {
			lastErr = fmt.Errorf("the reply was not the worth-remembering section or NONE")
			continue
		}
		claimsPath := c.ClaimsFile
		if claimsPath == "" {
			claimsPath = config.ClaimsFile()
		}
		written, err := harvestMemoryClaims(claimsPath, sess.ID, c.entryPrivacy(sess), memory, "micro-harvest", "")
		if err != nil {
			return result, err
		}
		sess.HarvestWatermark = covered
		sess.HarvestRetryAfter = nil
		result.Flushed = true
		result.Written = written
		result.Covered = covered
		c.logf("micro-harvest: session=%s written=%d covered=%d substantive=%d tool_turns=%d reason=%q",
			sess.ID, written, covered, result.Decision.SubstantiveTurns, result.Decision.ToolTurns, result.Decision.Reason)
		return result, nil
	}
	return result, lastErr
}

// microHarvestMemory validates a flush reply and returns the text the
// parser reads. NONE (the instructed empty answer) becomes a harvest
// section with no bullets, so the empty case stores nothing through
// exactly the same path as a full one. A reply with the heading but
// no valid bullet is still accepted when it says none under it; a
// reply with neither shape is malformed and earns the repair re-ask.
func microHarvestMemory(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if strings.EqualFold(trimmed, "NONE") || strings.EqualFold(trimmed, "- none") {
		return "## " + harvestHeading + "\n- none\n", true
	}
	if !strings.Contains(text, "## "+harvestHeading) && !strings.Contains(text, "## "+legacyHarvestHeading) {
		return "", false
	}
	if len(parseMemoryHarvest(text)) == 0 && !strings.Contains(strings.ToLower(text), "none") {
		return "", false
	}
	return redact.SecretsInText(text), true
}

// microHarvestInstruction is the ephemeral user turn a flush appends.
// It is never written to the session, for the same reason the fold's
// instruction is not. The boundary quote names where the dirty window
// starts, because the model sees the whole conversation and the
// watermark is a harness count it cannot see; without it every flush
// would re-report the oldest facts and crowd new ones out of the cap.
func microHarvestInstruction(sess *sessionstore.Session, dirtyFrom, attempt int, prevErr error) string {
	var b strings.Builder
	b.WriteString("Pause the work and note only what is worth remembering in future sessions from this conversation. ")
	if boundary := dirtyBoundaryQuote(sess, dirtyFrom); boundary != "" {
		fmt.Fprintf(&b, "Consider only the part of the conversation starting with this user message: %q. Anything before it was already recorded. ", boundary)
	} else {
		b.WriteString("Consider only the part of the conversation after the most recent summary, if there is one. ")
	}
	b.WriteString("Do not repeat anything an earlier summary already records as worth remembering long term.\n\n")
	b.WriteString("Reply with exactly this section and nothing else:\n\n## " + harvestHeading + "\n")
	b.WriteString("Rules, corrections, decisions, and preferences worth remembering in future sessions, ")
	b.WriteString(harvestBulletShape)
	b.WriteString("\n\nIf there is nothing worth remembering, reply with exactly NONE and nothing else. Do not call a tool, do not continue the work, and do not summarise the conversation.")
	if attempt > 1 && prevErr != nil {
		fmt.Fprintf(&b, "\n\nThat last reply could not be used: %s. Reply with only the section above, or exactly NONE.", prevErr)
	}
	return b.String()
}

// dirtyBoundaryQuote is the opening of the first real user message in
// the dirty window, bounded so the instruction stays small however
// long that message was.
func dirtyBoundaryQuote(sess *sessionstore.Session, dirtyFrom int) string {
	if sess == nil || dirtyFrom < 0 || dirtyFrom >= len(sess.Messages) {
		return ""
	}
	for _, message := range sess.Messages[dirtyFrom:] {
		if message.Role != llm.RoleUser || message.Compaction != nil {
			continue
		}
		text := strings.Join(strings.Fields(realUserText(message.Content)), " ")
		if text == "" {
			continue
		}
		if runes := []rune(text); len(runes) > 140 {
			text = string(runes[:140])
		}
		return text
	}
	return ""
}
