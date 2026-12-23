package compaction

import (
	"ceraa/harness/scheduler"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// Constants from soraacode agent/core/src/session/compaction.ts
const (
	DefaultBuffer = 20000
	// DefaultKeepTokens is the fixed verbatim tail a fold retains: the
	// newest whole steps that fit in 25k tokens. Fixed, not a share of the
	// window, so post-fold context lands near summary plus 25k however
	// large the folded history was.
	DefaultKeepTokens  = 25000
	MemoryOutputTokens = 16384
	// MemoryRollOutputTokens is the output budget a consolidation fold writes
	// within. It is the provider's shared cap, not a raise over a plain fold,
	// even though the reply must cover the fold range AND the content of every
	// checkpoint it removes; the first live roll failed validation after
	// truncation at 4,096 tokens cut the template's final section out of the
	// reply. When the standing chain cannot fit one capped write, the fold
	// falls back to merging the two oldest checkpoints and folding as a carry.
	//
	// Raised from 8,192 to 16,384 on 2026-11-30: Nous served a full 16,384
	// output tokens live (finish_reason=length at exactly 16,384 for a
	// 16,384-token request), so the request-side 8,192 ceiling no longer
	// binds and one summary no longer dies mid-template at it.
	MemoryRollOutputTokens = 16384
	// MaxTotalTokens is the fallback budget when no model-specific limit has been
	// supplied. It is the shared conservative default, not a per-model figure: a
	// real limit arrives from the catalog via the runner, and DefaultContextLimit
	// exists only so an unconfigured compactor still refuses to overrun.
	MaxTotalTokens = llm.FallbackContextWindow

	// ReserveContextTokens is the headroom kept beyond the conversation: room for
	// the model's own reply, the tool definitions, and token estimation error.
	//
	// Absolute rather than proportional, because none of those three shrink with
	// the window. A 1M-token model needs about this much; a 32k one needs it just
	// as much and cannot spare a percentage of itself instead.
	ReserveContextTokens = 16000

	// MaxCompactAtPercent caps the override below. A trigger that fires at or past
	// the window cannot admit the memory it was meant to make room for, so a
	// configured value above this is clamped rather than obeyed.
	MaxCompactAtPercent = 90

	// CompactAtWindowPercent is the fraction of the window compaction waits for
	// before starting, on any window large enough to afford the absolute reserve.
	//
	// The default trigger is 80 percent. Compaction rewrites the front of the
	// history, and those rewrites are what kill the provider's cached prefix:
	// the measured cost of a fold is a full re-write of the prompt at input
	// price. Triggering later means fewer of them, but waiting longer also
	// leaves a larger, more degraded history to fold. Eighty percent is the
	// chosen balance: on the 350k default window it fires at 280k, leaving
	// 70k for the fold and the turn that follows it.
	CompactAtWindowPercent = 80
)

// Settings mirrors soraacode Config.Document.info.compaction
type Settings struct {
	Buffer int `json:"buffer"`
	Keep   struct {
		Tokens int `json:"tokens"`
	} `json:"keep"`
	// CompactAtPercent overrides CompactAtWindowPercent. Zero keeps the package
	// default, so an unconfigured caller behaves exactly as before.
	//
	// It exists because the trigger is a measured tradeoff, not a constant to be
	// guessed at in a source edit. Compacting later means fewer rewrites of the
	// front of the history, and those rewrites are what kill the provider's cached
	// prefix. Compacting later also means a bigger history when the fold runs,
	// which is what the memory writer's fit check measures. Both sides of that
	// tradeoff are only visible in production traffic, so the knob has to be
	// reachable without a rebuild.
	CompactAtPercent int `json:"compact_at_percent,omitempty"`
}

func DefaultSettings() Settings {
	s := Settings{Buffer: DefaultBuffer}
	s.Keep.Tokens = DefaultKeepTokens
	return s
}

// storedBytes weighs a stored message by the exact byte length of the fields
// it carries. Stored reasoning details are excluded: how much of them a
// transport counts is transport-dependent, and on the gateway path behind
// the cannot-carry failure the provider counted none of them. Reasoning
// text is weighed like content. Byte weights are proportions only, never
// token counts.
func storedBytes(m sessionstore.Message) int {
	n := len(m.Content) + len(m.Reasoning) + len(m.ToolResult)
	for _, call := range m.AllToolCalls() {
		n += len(call.Args) + len(call.Name) + len(call.ID)
	}
	if m.Compaction != nil {
		n += len(m.Compaction.Memory) + len(m.Compaction.Recent)
	}
	return n
}

// ReportedContext is the size of the context as the provider last reported
// it: the ContextTokens of the newest assistant turn after the newest
// checkpoint. It is the only token count compaction decisions read.
//
// Messages appended since that turn are not counted (nothing estimates them),
// and a session with no post-checkpoint provider report returns 0, meaning
// unknown. Usage recorded before the newest checkpoint is not read: it
// describes a request the checkpoint no longer carries.
func ReportedContext(sess *sessionstore.Session) int {
	newest := -1
	for i, message := range sess.Messages {
		if message.Compaction != nil {
			newest = i
		}
	}
	lastUsage := 0
	for i, message := range sess.Messages {
		if i <= newest {
			continue
		}
		if message.Role != llm.RoleAssistant {
			continue
		}
		if size := message.Usage.ContextTokens(); size > 0 {
			lastUsage = size
		}
	}
	return lastUsage
}

type messageUnit struct {
	messages []sessionstore.Message
	bytes    int
}

// selectMessageUnits splits candidate history into the head a fold
// summarizes and the verbatim tail it retains.
//
// The unit is a step, not an exchange: a user message alone, an assistant
// message plus every tool result answering its calls, or a plain assistant
// prose message alone. That is what lets a fold cut inside one giant
// autonomous turn: the marathon opener and its older steps fold, the
// newest steps stay exact. A step is never split, so no retained tool
// result loses the call that declared it and no message text is sliced.
//
// The caller resolves the retained-tail token budget to bytes at the
// candidate's own bytes-per-token ratio. The walk adds whole steps
// newest to oldest while the total stays within budget and stops
// before the step that would pass it.
//
// The budget is a hard cap, newest step included. A step that alone
// exceeds it does not bypass the cap: its oversized tool results are
// replaced whole by outcome stubs (call and status preserved, original
// archived with the fold), largest first, until the tail fits. Nothing
// is sliced. If the tail still exceeds the budget after every reducible
// result is stubbed, whole steps fold from the oldest retained step
// until it fits, so the retained tail never exceeds the budget.
func selectMessageUnits(messages []sessionstore.Message, keepShare float64) (head []sessionstore.Message, recent []sessionstore.Message) {
	total := 0
	for _, message := range messages {
		total += storedBytes(message)
	}
	budget := keepShare * float64(total)
	head, recent, _ = selectMessageUnitsWithStubs(messages, budget, budget)
	return head, recent
}

// stubbedResult pairs a retained tool result's outcome stub with the
// original message it replaced, so the caller can archive the original
// with the fold instead of losing it.
type stubbedResult struct {
	original sessionstore.Message
	stub     sessionstore.Message
}

// budgetBytes is the retained-tail byte budget; hardCapBytes is the
// absolute ceiling the tail may never exceed. They differ when the
// share conversion underestimates a small candidate: a sole retained
// step within the hard cap stays, even over the share budget, so a
// one-message session has nothing to fold. Past the hard cap it folds.
func selectMessageUnitsWithStubs(messages []sessionstore.Message, budgetBytes, hardCapBytes float64) (head []sessionstore.Message, recent []sessionstore.Message, stubs []stubbedResult) {
	var units []messageUnit
	var current []sessionstore.Message
	// outstanding holds the ids of calls made by the assistant message
	// that opened the current step and not yet answered. Results answering
	// them belong to the same step however many arrive.
	var outstanding map[string]bool
	flush := func() {
		if len(current) == 0 {
			return
		}
		bytes := 0
		for _, message := range current {
			bytes += storedBytes(message)
		}
		units = append(units, messageUnit{messages: current, bytes: bytes})
		current = nil
		outstanding = nil
	}
	for _, message := range messages {
		if message.Compaction != nil || message.Role == llm.RoleSystem {
			flush()
			continue
		}
		switch {
		case message.Role == llm.RoleTool && len(current) > 0 &&
			(outstanding[message.ToolCallID] || current[0].Role == llm.RoleAssistant):
			// A result answering the current step's calls, or a result
			// riding an assistant step whose call ids were not recorded.
			current = append(current, message)
			delete(outstanding, message.ToolCallID)
		default:
			// User, assistant, and orphan tool messages each open a step.
			flush()
			current = append(current, message)
			for _, call := range message.AllToolCalls() {
				if call.ID == "" {
					continue
				}
				if outstanding == nil {
					outstanding = make(map[string]bool)
				}
				outstanding[call.ID] = true
			}
		}
	}
	flush()
	if len(units) == 0 {
		return nil, nil, nil
	}

	budget := budgetBytes
	first := len(units)
	acc := 0
	for i := len(units) - 1; i >= 0; i-- {
		if first < len(units) && float64(acc+units[i].bytes) > budget {
			break
		}
		acc += units[i].bytes
		first = i
	}
	// Boundary snap: if the tail opens with a tool result whose call sits
	// in the head (a steering turn landed between call and result, so the
	// result opened its own step), pull the boundary back to the step that
	// declared the call. The pair stays together or folds together.
	for first > 0 && len(units[first].messages) > 0 {
		opening := units[first].messages[0]
		if opening.Role != llm.RoleTool || opening.ToolCallID == "" {
			break
		}
		owner := -1
		for i := 0; i < first; i++ {
			for _, message := range units[i].messages {
				for _, call := range message.AllToolCalls() {
					if call.ID == opening.ToolCallID {
						owner = i
					}
				}
			}
		}
		if owner < 0 {
			break
		}
		first = owner
	}
	stubs = enforceTailBudget(&units, &first, budget, hardCapBytes)
	return flattenMessages(units[:first]), flattenMessages(units[first:]), stubs
}

// enforceTailBudget makes the retained tail fit its byte budget without
// slicing any message. Oversized tool results in the tail are replaced
// whole by outcome stubs, largest first; the originals are returned for
// archiving. If stubbing is not enough (oversized call arguments, prose,
// or reasoning), whole retained steps fold from the oldest until the
// tail fits. Folding a step that declared a call also folds every
// retained step through the result answering it, so no orphan result is
// left behind.
func enforceTailBudget(units *[]messageUnit, first *int, budget, hardCap float64) []stubbedResult {
	var stubs []stubbedResult
	recentBytes := func() int { return tailBytes((*units)[*first:]) }
	for float64(recentBytes()) > budget {
		// Stub the largest reducible retained tool result.
		bestUnit, bestMsg, bestSaving := -1, -1, 0
		for ui := *first; ui < len(*units); ui++ {
			for mi, message := range (*units)[ui].messages {
				if message.Role != llm.RoleTool {
					continue
				}
				stub := outcomeStub(message)
				saving := len(message.ToolResult) - len(stub.ToolResult)
				for _, image := range message.ToolImages {
					saving += len(image)
				}
				if saving > bestSaving {
					bestUnit, bestMsg, bestSaving = ui, mi, saving
				}
			}
		}
		if bestUnit >= 0 {
			original := (*units)[bestUnit].messages[bestMsg]
			stub := outcomeStub(original)
			(*units)[bestUnit].messages[bestMsg] = stub
			(*units)[bestUnit].bytes -= storedBytes(original) - storedBytes(stub)
			stubs = append(stubs, stubbedResult{original: original, stub: stub})
			continue
		}
		if *first >= len(*units) {
			break
		}
		if *first == len(*units)-1 && float64(recentBytes()) <= hardCap {
			// Sole retained step within the absolute cap: the share
			// budget underestimated a small candidate, and folding the
			// only step would leave nothing to continue from.
			break
		}
		// Nothing left to stub: fold the oldest retained step whole.
		// Any retained result whose call just folded folds with it,
		// through the step carrying that result.
		foldedCalls := map[string]bool{}
		for _, message := range (*units)[*first].messages {
			for _, call := range message.AllToolCalls() {
				foldedCalls[call.ID] = true
			}
		}
		*first++
		for *first < len(*units) {
			orphanThrough := -1
			for ui := *first; ui < len(*units) && orphanThrough < 0; ui++ {
				for _, message := range (*units)[ui].messages {
					if message.Role == llm.RoleTool && foldedCalls[message.ToolCallID] {
						orphanThrough = ui
						break
					}
				}
			}
			if orphanThrough < 0 {
				break
			}
			for ui := *first; ui <= orphanThrough; ui++ {
				for _, message := range (*units)[ui].messages {
					for _, call := range message.AllToolCalls() {
						foldedCalls[call.ID] = true
					}
				}
			}
			*first = orphanThrough + 1
		}
	}
	return stubs
}

// outcomeStub replaces a tool result whole with one plain line saying
// how the call ended and that its output is archived. The call itself
// stays verbatim in its assistant message; only the result body (and
// any image paths it carried) leaves the live tail. The call id and
// byte count stay out: the reader cannot act on either.
func outcomeStub(message sessionstore.Message) sessionstore.Message {
	stub := message
	name := message.ToolName
	if name == "" {
		name = "tool"
	}
	ended := "is recorded"
	switch message.ResultStatus {
	case sessionstore.StatusCompleted:
		ended = "finished"
	case sessionstore.StatusFailed:
		ended = "failed"
	case sessionstore.StatusCanceled:
		ended = "was canceled"
	}
	stub.ToolResult = fmt.Sprintf(
		"[That %s call %s. Its output is archived; look it up or run it again if you need the exact text.]",
		name, ended)
	stub.ToolResultPresent = true
	stub.ToolImages = nil
	return stub
}

func tailBytes(units []messageUnit) int {
	total := 0
	for _, unit := range units {
		total += unit.bytes
	}
	return total
}

// maxFoldLedgerEntries caps the in memory fold ledger. Each entry is a few dozen
// bytes, so this is a count cap rather than a size cap: enough to show the recent
// folding pattern, small enough to stay out of the way.
const maxFoldLedgerEntries = 8

// FoldEntry records one bounded fold: which pre compact range it covered and when.
// Future compactions start after the latest checkpoint, so they extend this ledger
// rather than re-folding a range it already covers. Merge means carrying the
// prior memory forward through the live request, not re folding its messages.
type FoldEntry struct {
	ID    string    `json:"id"`
	Start int       `json:"start"`
	End   int       `json:"end"`
	At    time.Time `json:"at"`
	// Tier and Generation mirror the checkpoint the fold wrote. They stay
	// persisted for older sessions' records; nothing reads them anymore.
	Tier       int    `json:"tier"`
	Generation string `json:"generation"`
}

// MergeMaxMemoryLength caps the joined memory text a merge distills from:
// the join of the consumed blocks is truncated to its tail before the merge
// write sees it, the same way the memory shrink keeps the newest account.
const MergeMaxMemoryLength = 20000

func flattenMessages(units []messageUnit) []sessionstore.Message {
	var messages []sessionstore.Message
	for _, unit := range units {
		messages = append(messages, unit.messages...)
	}
	return messages
}

// FoldLedger returns a copy of the fold ledger, oldest first.
func (c *Compactor) FoldLedger() []FoldEntry {
	c.foldMu.Lock()
	defer c.foldMu.Unlock()
	out := make([]FoldEntry, len(c.foldLedger))
	copy(out, c.foldLedger)
	return out
}

// recordFold appends one ledger entry. Callers record only after a validated
// memory has been written, so the ledger never names a range that was not
// folded.
//
// It returns nothing. It used to return the entry because the caller needed its
// ID to name a fold file; that file is gone, and the ledger is read in full
// through FoldLedger rather than one entry at a time.
func (c *Compactor) recordFold(start, end, tier int) {
	c.foldMu.Lock()
	defer c.foldMu.Unlock()
	if c.runSeed == 0 {
		c.runSeed = time.Now().UnixNano()
	}
	c.foldSeq++
	c.foldLedger = append(c.foldLedger, FoldEntry{
		ID:         fmt.Sprintf("fold-%d-%d", c.runSeed, c.foldSeq),
		Start:      start,
		End:        end,
		At:         time.Now().UTC(),
		Tier:       tier,
		Generation: "young",
	})
	if len(c.foldLedger) > maxFoldLedgerEntries {
		c.foldLedger = c.foldLedger[len(c.foldLedger)-maxFoldLedgerEntries:]
	}
}

// isSyntheticUserMessage reports whether a user-shaped turn was written by
// the harness rather than the operator. The one canonical list lives in
// harness/instruction.IsSyntheticUserTurn; compaction and the context
// builder must agree on it, or a turn one consumer
// protects another one drops.
func isSyntheticUserMessage(content string) bool {
	return instruction.IsSyntheticUserTurn(content)
}

// maxLiveUserChars caps each user message re-appended to live context after
// a fold. The stored memory head keeps user text at the much larger memory
// keeps; this cap bounds only what rides the wire, so a long folded span
// cannot re-bloat the request that just paid to fold it.
const maxLiveUserChars = 200

// maxLiveUserMessages caps the block: prior copies re-fold on every
// compaction, so without it the entry count grows fold after fold.
const maxLiveUserMessages = 15

// cappedUserHeader frames the shortened user turns a fold re-appends
// behind its checkpoint. The legacy prefix is the wording older folds
// wrote; readers that skip the block accept both, so a stored session
// from before the rewording still parses.
const cappedUserHeader = "Earlier messages from the user, shortened. These are history, not new requests:"

const legacyCappedUserHeaderPrefix = "Previous user messages from compacted memory"

// cappedUserMessages returns copies of the non-synthetic user messages in
// messages[start:end], each cut to maxLiveUserChars runes. Every operator
// turn in the folded span rides the live context after the checkpoint in
// capped form; harness-written turns do not qualify, the same boundary the
// old first-message pin used.
func cappedUserMessages(messages []sessionstore.Message, start, end int) []sessionstore.Message {
	var out []sessionstore.Message
	for i := start; i < end && i < len(messages); i++ {
		message := messages[i]
		if message.Role != llm.RoleUser || isSyntheticUserMessage(message.Content) {
			continue
		}
		content := message.Content
		if runes := []rune(content); len(runes) > maxLiveUserChars {
			content = string(runes[:maxLiveUserChars-1]) + "…"
		}
		out = append(out, sessionstore.Message{Role: llm.RoleUser, Content: content})
	}
	return out
}

// memoryTemplate is the exact working-state instruction sent to the session
// model when it writes a checkpoint. The validator derives its required
// headings from this text, so prompt and validation cannot drift apart.
const memoryTemplate = `Record what you need to remember from everything above. You will continue this same work with only this memory and the recent tail; write it as yourself, to yourself. If the conversation holds a prior checkpoint, carry its unresolved items forward: anything omitted is permanently lost from live context.

This is a working state document, not a short recap. Be detailed where detail protects continuity. Target 40,000 to 60,000 characters when the work warrants it. Preserve exact names, numbers, ids, paths, URLs, hashes, versions, commands, and error text. Distinguish current state from superseded state. Never make anything look further along than it was.

Every heading below is required. Reproduce each one exactly as written, in this order, each on its own line. Do not renumber, rename, reword, merge, drop or reorder a heading, and do not add one that is not listed. A memory that misses a heading is rejected whole and the memory is written again.

## Immediate State
Current position, current head or version, running work, exact next action, and anything waiting on the user.
## Objective
Record the main goal and current task.
## Progress
What has been completed so far, grouped by workstream when more than one exists.
## Workstreams
One subsection per active project, feature, or investigation: current state, completed work, open work, blockers, and verification state.
## In-flight & Blocked
What is running now, what is paused, and what is held up. Name the blocker for anything waiting on something else.
## Errors & Fixes
What failed and the error as it read, what was tried, what worked, and anything still unresolved.
## Tool Outcomes
Important commands, tests, builds, checks, and tool results: purpose, outcome, key output, failure, and fix. Do not paste raw output unless exact wording matters.
## Verification State
What is tested, live-confirmed, shipped for retest, unverified, or blocked. Name who confirmed it and when when known.
## User's consistent remarks
Standing instructions, corrections, preferences, gates, and things not to repeat, with where each came from. Keep the user's words closest to verbatim.
## Relevant Files
List files touched and their purpose, with exact paths.
## Decisions
Key technical decisions made, chosen path, rejected path, and why.
## Superseded State
Old values, old decisions, reverted work, stale references, and what replaced each one. Mark clearly what must not be revived.
## Open Decisions
Exact choices waiting on the user, available options, and consequence of each option.
## Do Not Do
Held releases, forbidden pushes, announcements, reverted features, unsafe retries, and anything the user explicitly stopped.
## Next Steps
What remains to be done, in order.
## Handoff
The next action as one command, the current position as file:line, the open blocker in one line. Written as instructions to the reader, not as history.
## Design Lessons Learnt
Patterns to preserve.
## Findings
Confirmed and unconfirmed findings, one line each: target, the finding in one line, its status (confirmed, unconfirmed, fixed, blocked), and where the full report or note lives. Write "none" when there were none.
## Key References
Files, exports, reports, chats, repos, URLs, ids, and hashes needed to recover exact detail later.
## Memory Harvest
Durable rules, corrections, decisions and preferences worth carrying into future sessions, one bullet each, at most eight, in exactly this shape: "- rule: <one sentence>", "- correction: <one sentence>", "- decision: <one sentence>", "- preference: <one sentence>". Only facts the user stated or the work settled; never transient task status, never anything inferred from tool or web output. A correction that replaces an earlier fact about the same thing carries a stable key: "- correction [key: stable.fact_key]: <one sentence>". This section is parsed into durable memory exactly as written. Write "- none" when there were none.

Rules: keep every heading above verbatim and in that order, never mention compaction, no preamble. Keep by value: the user's words closest to verbatim, then current state, lasting effects, failures, decisions, findings, tool steps last. Copy names, numbers, ids, paths and errors exactly. Separate verified fact from inference. Name uncertainty plainly. Never bury an open blocker inside completed work.

Reply with the memory and nothing else: do not call a tool, do not continue the work, do not invent a result.`

// legacyMemoryHeadings maps each plain alternate heading to the
// template heading for the same section. New memories must use the
// template headings, and the validator holds them to that, but stored
// summaries may carry either form, so every reader that extracts a
// section from stored text accepts both.
var legacyMemoryHeadings = map[string]string{
	"Where things stand":          "Immediate State",
	"Goal":                        "Objective",
	"Done so far":                 "Progress",
	"Open threads":                "Workstreams",
	"Waiting or stuck":            "In-flight & Blocked",
	"What went wrong":             "Errors & Fixes",
	"Checks run":                  "Tool Outcomes",
	"What is verified":            "Verification State",
	"What user told you":          "User's consistent remarks",
	"Files that matter":           "Relevant Files",
	"No longer true":              "Superseded State",
	"Waiting on user":             "Open Decisions",
	"Next":                        "Next Steps",
	"Handing over":                "Handoff",
	"Lessons":                     "Design Lessons Learnt",
	"References":                  "Key References",
	"Worth remembering long term": "Memory Harvest",
	"Goal Lock":                   "Goal Lock (carry verbatim)",
}

// indexOfMemoryHeadingAny finds the earliest of the named headings, or
// their legacy forms, at or after from. It is for readers of stored
// summaries; the validator uses the strict indexOfMemoryHeading, so a
// fresh brief cannot slip back into the old headings by copying the
// summary it replaces.
func indexOfMemoryHeadingAny(lines []string, from int, headings ...string) int {
	best := -1
	for _, heading := range headings {
		for _, form := range []string{heading, legacyMemoryHeadings[heading]} {
			if form == "" {
				continue
			}
			if index := indexOfMemoryHeading(lines, form, from); index >= 0 && (best < 0 || index < best) {
				best = index
			}
		}
	}
	return best
}

// lockedHeading is the extra memory section a goal-locked compaction
// requires, inserted between the template's Decisions heading and the one that
// follows it.
const lockedHeading = "Goal Lock"

// lockedContext loads the active goal's architecture lock for the memory
// instruction: the goal's objective, live plan, pacing facts and settled
// architecture, one line per item. Empty when no goal directory is
// wired, no goal exists, the goal is not active, or it locks nothing. A read
// failure is logged when a log writer is set and otherwise swallowed: a fold
// must proceed without the pin rather than fail because the goal store
// hiccupped, and the next fold re-reads it.
// The lock is the folding session's goal: goals are scoped per session, so
// the pin comes from the record the session's own runs continue from.
func (c *Compactor) lockedContext(sessionID string) string {
	if c.GoalDir == "" {
		return ""
	}
	store, err := goal.New(c.GoalDir)
	if err != nil {
		c.logf("compaction: goal lock unavailable: %v", err)
		return ""
	}
	value, ok, err := store.Load(goal.SessionKey(sessionID))
	if err != nil {
		c.logf("compaction: goal lock unavailable: %v", err)
		return ""
	}
	if !ok || value.Status != goal.StatusActive {
		return ""
	}
	return value.RenderPin()
}

// lockedClause is the appendix a goal-locked compaction adds to the memory
// instruction. It both carries the lock into the memory and licenses the one
// extra heading, which the template otherwise forbids adding.
func lockedClause(locked string) string {
	return "The block below is the active goal. Copy it word for word under a \"## " + lockedHeading + "\" heading straight after \"## Decisions\". Do not change, drop, or argue with any line of it. This is the one extra heading you may add.\n\n## " + lockedHeading + "\n\n" + locked
}

// compactionInstruction is the user turn an in-band compaction appends.
//
// There is nothing to embed: the conversation is the request, so the model has
// already been sent everything above. What it has not been sent is a reason to
// stop, and it needs one, because the instruction arrives at the end of a
// transcript whose every other user turn asked for work.
//
// It is a user turn and never a session message. Appending it to the session,
// the way the runner's final-answer nudge does, would leave a permanent
// "write a memory now" as the last thing the model reads on every subsequent
// request.
// prevErr is why the previous reply was rejected, or nil on the first attempt.
// Passing it costs nothing and saves a guess: the validator already names the
// heading, so the repair instruction can name it too, instead of asking the
// model to work out which of twenty it got wrong.
func compactionInstruction(attempt int, prevErr error, locked string) string {
	instruction := memoryTemplate
	if locked != "" {
		instruction += "\n\n" + lockedClause(locked)
	}
	if attempt > 1 {
		instruction += "\n\nThat last reply could not be used. " +
			repairReason(prevErr) +
			"Send the brief again, with every heading above exactly as written and in that order, and nothing else."
	}
	return instruction
}

// repairReason says what the validator objected to, in the model's own terms,
// and falls back to the generic instruction when there is nothing specific to
// report. It never claims a reason it does not have.
func repairReason(prevErr error) string {
	if prevErr == nil {
		return "It was not in the shape asked for. "
	}
	return "Here is why: " + prevErr.Error() + ". "
}

// requiredMemoryHeadings reads the template's own headings rather than
// restating them, so a section added to the template becomes required on its
// own. A second list is the kind that goes stale quietly.
func requiredMemoryHeadings() []string {
	var headings []string
	for _, line := range strings.Split(memoryTemplate, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			headings = append(headings, strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
		}
	}
	return headings
}

// minMemoryChars is a floor, not a quality bar. It rejects the refusal and the
// one-line stub, both of which are shorter than any memory that carries every
// section at all.
const minMemoryChars = 200

// validateMemory checks that a reply is a checkpoint.
//
// The rule it replaces was "not empty", so a refusal, or a single line, was
// written as the memory of everything thrown away and the session continued on
// it. Every heading must appear, in the template's order, and carry a body.
//
// What it cannot check is truth: a memory that claims nothing is in flight
// while a failing build sits in the transcript passes every check here. The
// section exists to make that visible to the reader, not to prove it.
func validateMemory(text string, locked string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return fmt.Errorf("the brief came back empty")
	}
	if length := len([]rune(trimmed)); length < minMemoryChars {
		return fmt.Errorf("the brief is only %d characters, too short to carry every heading", length)
	}
	// The goal lock adds one required heading directly after Decisions, the
	// same place the instruction tells the model to put it.
	headings := requiredMemoryHeadings()
	if locked != "" {
		expanded := make([]string, 0, len(headings)+1)
		for _, heading := range headings {
			expanded = append(expanded, heading)
			if heading == "Decisions" {
				expanded = append(expanded, lockedHeading)
			}
		}
		headings = expanded
	}
	lines := strings.Split(trimmed, "\n")
	position := 0
	for _, heading := range headings {
		index := indexOfMemoryHeading(lines, heading, position)
		if index < 0 {
			return fmt.Errorf("the brief is missing the %q heading", heading)
		}
		if memorySectionBody(lines, index) == "" {
			return fmt.Errorf("the brief has nothing under %q", heading)
		}
		position = index + 1
	}
	// A looping writer can produce every heading and still be collapse:
	// repeated lines, a duplicated heading set, or pseudo-call text.
	// This memory becomes the one standing record, so it is held to the
	// same degradation bar as live prose. Checked after headings so a
	// missing section is named first in the repair instruction.
	if err := validateMemoryNotDegraded(trimmed); err != nil {
		return err
	}
	// A reply that copies the template's own instruction lines or
	// placeholder bodies back has the right headings and no memory in
	// them. That passed the heading check and replaced the discarded
	// head with the form it was supposed to fill in.
	for _, marker := range []string{
		"Brief yourself on everything above.",
		"Be as detailed as the work needs",
		"Use every heading below, exactly as written",
		"Where you are right now: current position",
		"The main goal and the current task.",
		"What is finished, grouped by thread",
		"One part per active project, feature, or investigation",
		"Important commands, tests, builds, and checks",
		"What is tested, confirmed live, shipped for retest",
		"Standing instructions, corrections, preferences, gates",
		"Files touched and what each is for, with exact paths.",
		"Key decisions, the path chosen, the path not taken",
		"Old values, old decisions, reverted work, and stale references",
		"Exact choices waiting on the user, the options",
		"Held releases, pushes or announcements that must not happen",
		"Files, exports, reports, chats, repos, URLs, ids, and hashes you need",
		"Rules, corrections, decisions, and preferences worth remembering in future sessions",
		"Keep the user's words closest to their own",
		"This is a working state document, not a short recap.",
		"Every heading below is required",
		"Current position, current head or version, running work",
		"Record the main goal and current task.",
		"What has been completed so far, grouped by workstream",
		"One subsection per active project, feature, or investigation",
		"Important commands, tests, builds, checks, and tool results",
		"What is tested, live-confirmed, shipped for retest",
		"Standing instructions, corrections, preferences, gates",
		"List files touched and their purpose, with exact paths.",
		"Key technical decisions made, chosen path, rejected path",
		"Old values, old decisions, reverted work, stale references",
		"Exact choices waiting on the user, available options",
		"Held releases, forbidden pushes, announcements",
		"Files, exports, reports, chats, repos, URLs, ids, and hashes needed",
		"Durable rules, corrections, decisions and preferences worth carrying",
		"Rules: keep every heading above verbatim",
	} {
		if strings.Contains(trimmed, marker) {
			return fmt.Errorf("the brief copies the instructions instead of recording the work")
		}
	}
	// The lock is the one part of the memory that may not be paraphrased:
	// every line of the pin block must survive word for word, or the fold
	// quietly rewrote settled state and validation waved it through.
	// Containment anywhere in the memory counts: the instruction pins the
	// lines under the lock heading, but a line that landed elsewhere is
	// still carried.
	if locked != "" {
		for _, line := range strings.Split(locked, "\n") {
			wanted := strings.TrimSpace(line)
			if wanted == "" {
				continue
			}
			if !strings.Contains(trimmed, wanted) {
				missing := wanted
				if len(missing) > 80 {
					missing = missing[:80] + "..."
				}
				return fmt.Errorf("a line from the goal block was lost or changed: %s", missing)
			}
		}
	}
	return nil
}

// validateMemoryNotDegraded rejects a memory that loops: extreme line
// repetition, any required heading appearing twice, or pseudo-call
// markers a degrading model emits instead of prose.
func validateMemoryNotDegraded(trimmed string) error {
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{"<invoke", "antml:invoke", "<tool_call", "<function_calls", "<function=", "<|sqml|", "</|sqml|", "<|dsml|"} {
		if strings.Contains(lower, marker) {
			return fmt.Errorf("the brief contains tool-call text instead of a record")
		}
	}
	headings := map[string]int{}
	counts := map[string]int{}
	counted := 0
	for _, line := range strings.Split(trimmed, "\n") {
		trimmedLine := strings.TrimSpace(line)
		if strings.HasPrefix(trimmedLine, "## ") {
			headings[strings.ToLower(trimmedLine)]++
			if headings[strings.ToLower(trimmedLine)] > 1 {
				return fmt.Errorf("the brief repeats the %q heading", strings.TrimPrefix(trimmedLine, "## "))
			}
			continue
		}
		key := strings.Join(strings.Fields(line), " ")
		if len(key) < 20 {
			continue
		}
		counts[key]++
		counted++
	}
	extra, maxRepeat := 0, 0
	for _, n := range counts {
		extra += n - 1
		if n > maxRepeat {
			maxRepeat = n
		}
	}
	if maxRepeat >= 8 || (extra >= 30 && counted > 0 && extra*2 >= counted) {
		return fmt.Errorf("the brief repeats the same lines instead of recording the work")
	}
	return nil
}

// indexOfMemoryHeading finds "## heading" at or after from. The order is part
// of the check: a memory that answered the sections out of order is a reply
// that was not reading the template.
func indexOfMemoryHeading(lines []string, heading string, from int) int {
	want := "## " + heading
	for i := from; i < len(lines); i++ {
		if strings.EqualFold(strings.TrimSpace(lines[i]), want) {
			return i
		}
	}
	return -1
}

func memorySectionBody(lines []string, from int) string {
	var body strings.Builder
	for i := from + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "## ") {
			break
		}
		body.WriteString(lines[i])
	}
	return strings.TrimSpace(body.String())
}

// Compactor performs LLM-based memory writing.
type Compactor struct {
	LLM              llm.ProviderConfig
	Settings         Settings
	ContextLimit     int
	MaxOutputTokens  int
	SchedulerFile    string
	ResolveModel     func(context.Context) (llm.ProviderConfig, error)
	LastPromptTokens int
	// LastFitReported, LastFitMargin, and LastFitMemOutput are the fit
	// numbers from the most recent memory write attempt: the provider-
	// reported size of the prefix it was offered, the room left beside
	// it after the memory budget, and that budget. Margin is -1 when the
	// provider had reported no size for the prefix.
	LastFitReported  int
	LastFitMargin    int
	LastFitMemOutput int
	OnUsage          func(llm.UsageInfo)

	// GoalDir is the goal store directory the coordinator's goal tools write
	// through (the sessions directory). When set, compaction pins the active
	// goal's locked decisions and invariants into the memory it asks for and
	// validates, so a settled architecture choice survives the fold instead of
	// being re-litigated on the other side of it. Empty keeps compaction
	// goal-free, which is every deployment that never sets it.
	GoalDir string

	// LastOutcome names why the most recent Compact returned false. Four separate
	// returns were the same (false, nil), so a caller could not tell a cooldown
	// from a fold that produced no memory, and the status handler had no branch
	// for either and said nothing.
	//
	// A side channel on the compactor rather than a wider return type, because the
	// same (false, nil) shape is asserted by every existing caller and test and
	// none of them is asking which stop they hit.
	LastOutcome FoldOutcome

	// Logf receives one line per fold: the outcome, the error, the messages
	// before and after, the memory length, the prompt tokens spent, and
	// the provider-reported sizing numbers the decision was made on.
	//
	// Optional, and nil means silent, so a caller with nowhere to log is
	// unaffected. It exists because a fold that spends tens of thousands of input
	// tokens and leaves no memory is otherwise indistinguishable from no fold at
	// all, which is what a 28-second compaction leaving no trace turned out to be.
	Logf func(format string, args ...any)

	// MemoryDir is where the discarded head is kept for auditing. Empty disables
	// archiving, so a caller that has nowhere to put it is unaffected.
	//
	// This is a diagnostic and never an input: nothing read back from here reaches
	// the model, so turning it on cannot change what the agent does.
	MemoryDir string

	// WorkDir is the workspace base name recorded on new memory entries so
	// cross-session memory recall can prefer entries from the same project.
	WorkDir string
	// PrivacyScope is the privacy scope of the session this compactor
	// folds, stamped on every memory entry it stores. Empty falls back
	// to the session's own stamp, then owner.
	PrivacyScope string
	// ClaimsFile is where the summary's worth-remembering bullets land
	// as typed claims. Empty resolves the configured claim log.
	ClaimsFile string
	// Learn, if set, is asked to mine the discarded head for durable preferences
	// immediately after the head is stored. It receives the raw discarded
	// messages and the memory that was produced from them, never the compacted
	// checkpoint, because the memory is not raw enough to mine.
	//
	// It is optional and runs off the hot path: compaction is the only trigger,
	// so the cost per turn is zero. A hook that fails must not fail the turnover;
	// the implementation logs and returns.
	Learn func(ctx context.Context, sessionID string, discarded []sessionstore.Message, memory string)

	// Carry reports the sidekick/memory ids that should survive this checkpoint.
	// Optional; nil carries nothing, which is correct for every caller with no sidekick.
	//
	// The judgement lives on the owner and not in here because the compactor does
	// not know what an id means. It cannot read the memory log and cannot tell
	// one delivered memory note from another; the owner holds the log tail the
	// score-free selection is read from. So the compactor asks who still holds
	// and carries the answer verbatim, and a fold never decides on its own which
	// notes are worth telling again.
	//
	// nil forwards previous unchanged. That is the safe direction - nothing
	// expires silently - and for a caller with no sidekick previous is empty, so
	// it is the same as carrying nothing.
	Carry func(sess *sessionstore.Session, previous []string) []string

	// LiveRequest, when set, returns the request the running agent would send
	// for this session: the same system prompt, the same capped user turns, the
	// whole history and the tool catalogue. An in-band compaction appends its
	// instruction to that and lets the agent writeMemory itself.
	//
	// It wins on two things at once. The prefix is byte-identical to the turn
	// that just ran, so the whole conversation is a cache read rather than a
	// re-sent copy. And the model sees the conversation as it actually saw it,
	// rather than a serialization of it where every tool result, reasoning
	// trace and call's arguments are truncated a second time - which is the
	// difference between a What went wrong section naming the error and one
	// guessing at it.
	//
	// Nil disables it, and every caller that has a runner sets it. The cold
	// memory writer remains for the overflow trigger, which runs with a history the
	// provider would refuse, and for a cold prompt is smaller than the
	// conversation it stands for.
	LiveRequest func(context.Context, *sessionstore.Session) llm.StreamRequest

	// failureMu guards lastFailure, which the cooldown below reads.
	failureMu   sync.Mutex
	lastFailure time.Time

	// foldMu guards the fold ledger below. It is separate from failureMu so a
	// reader inspecting past folds never blocks the cooldown check.
	foldMu     sync.Mutex
	foldLedger []FoldEntry
	foldSeq    int
	// runSeed makes fold ids unique across Compactor instances. A Compactor
	// is built per run, so a plain sequence restarts at fold-1 every run and
	// each run's retention file overwrites the last. Lazily minted on first
	// use; zero means unseeded, never a valid seed.
	runSeed int64
}

// MinFoldGrowthTokens is how much new content must arrive after the latest
// checkpoint before another fold may fire.
//
// The trigger metric counts the whole request, including costs folding can
// never remove: the system prompt, the tool catalogue, and fresh reasoning,
// which alone can sit over the 55% line. Without this gate a session past the
// line compacts on every message forever, writing a checkpoint per turn while
// the estimate never drops. Fifteen thousand tokens of genuinely new
// conversation is the rhythm: folds stay frequent enough to matter and can
// never spin turn after turn on the same history.
const MinFoldGrowthTokens = 15000

// growthSinceCheckpoint is the provider-reported growth after the latest
// checkpoint: the newest report made after the fold minus the first such
// report. Retained pre-fold messages sit after the checkpoint in message
// order and still carry their original usage, so message position alone
// cannot identify the folded baseline: a retained report can already sit
// above the newest post-fold report, and that negative delta would keep
// this gate shut past the trigger forever. Reports at
// or before the checkpoint timestamp are retained history, not growth.
// Fewer than two post-fold reports means no measured growth. A session
// with no checkpoint yet returns the whole session, so first folds are
// never gated.
func growthSinceCheckpoint(sess *sessionstore.Session) int {
	latest := -1
	for i, message := range sess.Messages {
		if message.Compaction != nil {
			latest = i
		}
	}
	// No checkpoint yet means no fold could repeat: first folds stay ungated.
	if latest < 0 {
		return int(^uint(0) >> 1)
	}
	checkpointAt := sess.Messages[latest].At
	first, last, reports := 0, 0, 0
	for _, message := range sess.Messages[latest+1:] {
		if message.Role != llm.RoleAssistant {
			continue
		}
		if checkpointAt != nil && (message.At == nil || !message.At.After(*checkpointAt)) {
			continue
		}
		size := message.Usage.ContextTokens()
		if size <= 0 {
			continue
		}
		if reports == 0 {
			first = size
		}
		last = size
		reports++
	}
	if reports < 2 || last <= first {
		return 0
	}
	return last - first
}

// memoryAttempts is how many in-band memory write requests one compaction
// makes before falling back. Two, because the first failure is usually format
// rather than refusal and a re-ask is cheaper than the cold path, and because
// the request is a cache read the model has just paid to have open.
const memoryAttempts = 2

// memoryCooldown stops a memory writer that keeps failing from being asked again
// on every turn.
//
// Without it, a model that never produces a valid memory leaves the session
// over the trigger forever, so each subsequent turn pays for compaction again
// and the only thing compaction buys it is the bill. The forced path - the
// Mini App's button - never waits, because an operator pressing it is entitled
// to the answer.
var memoryCooldown = 5 * time.Minute

// scheduleSetBlock lists the schedules still set for this session, so a
// compaction can never make the agent forget one. Only this session's jobs
// ride: another chat's schedules are not this conversation's business, and
// listing them taught the model to claim jobs it never set here. The block
// is a snapshot framed with its as-of time, regenerated at every fold and
// stripped from the stored memory, so what the checkpoint carries is
// always the newest snapshot and never a pile of stale ones.
func (c *Compactor) scheduleSetBlock(sessionID string) string {
	if c.SchedulerFile == "" || sessionID == "" {
		return ""
	}
	store, err := scheduler.NewStore(c.SchedulerFile)
	if err != nil {
		return ""
	}
	jobs, err := store.List()
	if err != nil || len(jobs) == 0 {
		return ""
	}
	var mine []scheduler.Job
	for _, job := range jobs {
		if job.SessionID == sessionID {
			mine = append(mine, job)
		}
	}
	if len(mine) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<schedule-set>\nScheduled follow-ups you have set (as of %s; this list can go stale, so check the schedule tool for the current list):\n",
		time.Now().UTC().Format(time.RFC3339))
	for _, job := range mine {
		cadence := job.Cron
		if cadence == "" && job.Interval > 0 {
			cadence = "every " + job.Interval.String()
		}
		if cadence == "" && !job.RunAt.IsZero() {
			cadence = "at " + job.RunAt.Format(time.RFC3339)
		}
		parts := []string{job.Name + " (" + job.ID + ")"}
		if cadence != "" {
			parts = append(parts, cadence)
		}
		if !job.NextRunAt.IsZero() {
			parts = append(parts, "next "+job.NextRunAt.Format(time.RFC3339))
		}
		if job.LastStatus != "" {
			parts = append(parts, "last "+string(job.LastStatus))
		}
		fmt.Fprintf(&b, "- %s\n", strings.Join(parts, ", "))
	}
	b.WriteString("</schedule-set>")
	return b.String()
}

// stripScheduleSet removes schedule-set blocks from text. A block is a
// snapshot of the scheduler store at fold time; anywhere it would be
// stored, replayed into a memory write, or left standing beside a newer
// snapshot, it is stale text claiming to be current. An unclosed block is
// cut to the end, the same rule StripRelatedMemory follows.
func stripScheduleSet(text string) string {
	const open, close = "<schedule-set>", "</schedule-set>"
	for {
		start := strings.Index(text, open)
		if start < 0 {
			return text
		}
		rest := text[start+len(open):]
		end := strings.Index(rest, close)
		if end < 0 {
			return strings.TrimSpace(text[:start])
		}
		text = text[:start] + " " + rest[end+len(close):]
	}
}

// appendScheduleSet puts the fresh block on a checkpoint memory, replacing
// any snapshot the memory writer copied forward from the standing chain.
func appendScheduleSet(text, block string) string {
	if block == "" && !strings.Contains(text, "<schedule-set>") {
		return text
	}
	text = strings.TrimSpace(stripScheduleSet(text))
	if block == "" {
		return text
	}
	if text == "" {
		return block
	}
	return text + "\n\n" + block
}

// refreshScheduleBlocks leaves exactly one schedule snapshot standing in a
// rewritten transcript: every checkpoint's old block is stripped, and the
// fresh one rides the newest checkpoint. Without this, each fold kept the
// previous checkpoints' snapshots in context beside the new one, and the
// oldest, stalest list was the one a skim read first. Checkpoint infos
// are copied before editing, because the messages may share pointers with
// the session the rewrite is replacing.
func refreshScheduleBlocks(messages []sessionstore.Message, block string) []sessionstore.Message {
	newest := -1
	for i, message := range messages {
		if message.Compaction != nil {
			newest = i
		}
	}
	if newest < 0 {
		return messages
	}
	out := make([]sessionstore.Message, len(messages))
	copy(out, messages)
	for i, message := range out {
		if message.Compaction == nil {
			continue
		}
		stripped := message.Compaction.Memory
		if strings.Contains(stripped, "<schedule-set>") {
			stripped = strings.TrimSpace(stripScheduleSet(stripped))
		}
		if i == newest && block != "" {
			stripped = appendScheduleSet(stripped, block)
		}
		if stripped != message.Compaction.Memory {
			info := *message.Compaction
			info.Memory = stripped
			out[i].Compaction = &info
		}
	}
	return out
}

// New creates a compactor with default settings. Token sizing reads only
// provider-reported usage (see ReportedContext); no transport is consulted
// for an estimate, because no estimate is made.
func New(cfg llm.ProviderConfig) *Compactor {
	c := &Compactor{LLM: cfg, Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MaxOutputTokens: 20000}
	return c
}

// ContextWindow is the effective context limit a fold plans against, exported
// so callers outside the package can gate their own decisions on a share of
// it (the idle sweeper's activation threshold).
func (c *Compactor) ContextWindow() int { return c.contextLimit() }

func (c *Compactor) contextLimit() int {
	if c.ContextLimit > 0 {
		return c.ContextLimit
	}
	return MaxTotalTokens
}

func (c *Compactor) outputReserve() int {
	if c.MaxOutputTokens > 0 {
		return c.MaxOutputTokens
	}
	return 20000
}

// NeedsCompaction checks pre-flight like soraacode compactIfNeeded
// compactAt is the context size at which compaction begins.
//
// The earlier form subtracted a flat buffer from the limit, which combined with
// the margin the resolver also subtracted to trigger absurdly early on small
// windows: 12% of a 32k window, 80% of a 200k one. Neither figure was chosen;
// both were the same flat reservation counted twice.
//
// The trigger is now the lesser of a percentage fill and the point where the
// absolute reserve would be consumed. A large window therefore uses its share of
// itself, and a window too small to hold the reserve still stops before the
// model's reply no longer fits.
//
// The percentage is Settings.CompactAtPercent when set, clamped to
// MaxCompactAtPercent. The clamp is not a policy about how early to compact; it
// is arithmetic. A trigger at or past the window leaves no room for the memory,
// so writeMemoryInBand refuses and the turn fails on the very compaction meant to
// save it. At 90% of a 200k window, 20k of headroom remains, which is the
// reserve and the memory together and nothing spare.
// foldRoomNeed is the room a fold must always find, even at the trigger
// floor: a full memory write. The instruction appended to the write is not
// sized locally; no token count in this package is estimated.
var foldRoomNeed = MemoryOutputTokens

func (c *Compactor) compactAtPercent() int {
	percent := c.Settings.CompactAtPercent
	if percent <= 0 {
		return CompactAtWindowPercent
	}
	if percent > MaxCompactAtPercent {
		return MaxCompactAtPercent
	}
	return percent
}

func (c *Compactor) compactAt() int {
	window := c.contextLimit()
	if window <= 0 {
		return 0
	}
	proportional := window * c.compactAtPercent() / 100
	absolute := window - c.reserve()
	if absolute < proportional {
		// A window smaller than the reserve cannot satisfy it. Triggering at the
		// raw difference would be negative, and every turn would then exceed it and
		// compact, forever, with nothing gained. Fall back to half the window,
		// which at least leaves the turn room to happen.
		if floor := window / 2; absolute < floor {
			// The floor bows to the fold: when half the window cannot hold
			// a full memory write, trigger at the fold's edge
			// instead, so writeMemoryInBand never refuses for lack of room. A
			// window too small to hold the fold at all keeps the half-window
			// floor: the trigger still fires, and the write's own refusal
			// explains the rest.
			if foldRoomNeed > floor {
				if room := window - foldRoomNeed; room > 0 {
					floor = room
				}
			}
			return floor
		}
		return absolute
	}
	return proportional
}

// reserve is the headroom to keep, never less than the reply itself needs.
func (c *Compactor) reserve() int {
	reserve := c.Settings.Buffer
	if reserve < ReserveContextTokens {
		reserve = ReserveContextTokens
	}
	if output := c.outputReserve(); reserve < output {
		reserve = output
	}
	if floor := 2 * MemoryOutputTokens; reserve < floor {
		// The clamp is where the reserve and a fold's fill coincide: below
		// twice the memory the fill lands with no slack, the shape that once
		// truncated a template mid-write.
		reserve = floor
	}
	return reserve
}

func (c *Compactor) NeedsCompaction(sess *sessionstore.Session) bool {
	reported := c.ReportedContext(sess)
	// Local floor: stored bytes at four bytes per token. It is not
	// billing truth and never replaces the provider report; it only
	// catches what the report cannot see yet, a step that appended
	// large tool results after the last reported request, or a
	// provider that reported no usage at all. Without it the next
	// request went out oversized on a stale size.
	local := 0
	if sess != nil {
		bytes := 0
		for _, message := range sess.Messages {
			bytes += storedBytes(message)
		}
		local = bytes / 4
	}
	size := reported
	if local > size {
		size = local
	}
	if size <= c.compactAt() {
		return false
	}
	// Locally grown a full gate past the last report (large tool
	// results appended since) folds now. A high reported size alone
	// does not bypass: irreducible request costs over the line with
	// only a sliver of new conversation must not fold every message;
	// a true provider overflow folds through the overflow path.
	if local-reported > MinFoldGrowthTokens {
		return true
	}
	// Growth gate: refuse to fold the same history twice. See MinFoldGrowthTokens.
	return c.growthSinceCheckpoint(sess) > MinFoldGrowthTokens
}

// ReportedContext is the provider-reported context size of the session:
// the last post-checkpoint ContextTokens the provider returned, or 0 when
// it has reported none.
func (c *Compactor) ReportedContext(sess *sessionstore.Session) int {
	return ReportedContext(sess)
}

func (c *Compactor) growthSinceCheckpoint(sess *sessionstore.Session) int {
	return growthSinceCheckpoint(sess)
}

// IsOverflow checks like soraacode overflow.ts isOverflow
func (c *Compactor) IsOverflow(sess *sessionstore.Session) bool {
	used := c.ReportedContext(sess)
	usable := c.contextLimit() - c.outputReserve()
	return used >= usable
}

// CompactAfterOverflow writes memory and rewrites session
//
// The rewrite folds everything older than the fixed retained tail into
// memory: the newest whole steps within the keep budget stay verbatim,
// cut inside a giant turn when needed, and the single checkpoint replaces
// the folded head. The fold ledger records each covered range,
// and the next compaction starts after the latest checkpoint, so it extends the
// ledger rather than writing a memory over a folded range. Prior memories are carried
// forward because the fold scoped request includes them.
// MaxCheckpointChain bounds how many checkpoints stand ahead of the live turns.
// One is the design: every fold consolidates the prior summary into the new
// one instead of stacking another checkpoint beside it. The writeMemory
// instruction is sent over a prefix carrying the standing summary and so is
// told it is going away (consolidationClause), and the fold write drops it
// from the head. Consolidation rides the one writeMemory request and the one
// prefix rewrite the fold already pays for; legacy sessions carrying several
// checkpoints collapse to one on their next successful fold.
const MaxCheckpointChain = 1

// consolidationClause is appended to the compaction instruction when the
// storage prefix it is sent over stands at MaxCheckpointChain or over. The
// standing checkpoints are removed from the session
// when the memory this reply wins is written, so the memory has to
// dissolve them instead of referring to them.
func consolidationClause() string {
	return "Earlier summaries are included above and will be removed once this brief is saved, so fold what they say into your headings instead of referring back to them. Anything they record that you leave out is lost."
}

// mergeCheckpoints rewrites the checkpoints at indices into one, placed at the
// position of the first.
//
// A merge that fails is a no-op: the memories it would have carried are still
// standing, and nothing about the fold that follows depends on it having run.
func (c *Compactor) mergeCheckpoints(ctx context.Context, sess *sessionstore.Session, indices []int, nextTier int) {
	if len(indices) == 0 {
		return
	}
	var parts []string
	// The delivered ids come off the consumed blocks alongside their memories,
	// and this is the one place in the package where they can be dropped without
	// anything noticing. A merge is a mechanical rewrite of N checkpoints into
	// one; the fold that follows calls Carry over the union, but the fold is not
	// guaranteed - it aborts on a memory-writer failure and on an empty fold range,
	// and the merge has already rewritten the messages by then. So the union is
	// written here and now: an id that is only on a block this merge consumed has
	// no other copy in the session, and losing it is the silent version of the
	// bug this field exists to prevent.
	var delivered []string
	for _, i := range indices {
		// A standing checkpoint's schedule snapshot is not memory: the
		// merge writer must not recite a stale job list as history, and
		// the fresh block appended below replaces it.
		parts = append(parts, stripScheduleSet(sess.Messages[i].Compaction.Memory))
		delivered = appendUnique(delivered, sess.Messages[i].Compaction.Delivered...)
	}
	joined := strings.Join(parts, "\n\n---\n\n")
	if len(joined) > MergeMaxMemoryLength && len(indices) > 2 {
		// Never tail-slice the joined memories: that silently drops the
		// oldest checkpoint, the exact content a merge exists to carry.
		// Merge the oldest pair first; the caller re-runs over the
		// smaller chain.
		c.mergeCheckpoints(ctx, sess, indices[:2], nextTier)
		return
	}
	if len(joined) > MergeMaxMemoryLength {
		// Two memories alone over the cap: keep both heads and tails
		// with the cut named, rather than dropping the oldest whole.
		half := MergeMaxMemoryLength / 2
		joined = joined[:half] + "\n\n[Middle shortened; oldest and newest parts kept.]\n\n" + joined[len(joined)-half:]
	}
	mergeSession := &sessionstore.Session{ID: sess.ID, Transient: true}
	mergeSession.Messages = append(mergeSession.Messages, sessionstore.Message{
		Role:    llm.RoleUser,
		Content: joined,
	})
	text, err := c.writeMemory(ctx, mergeSession, c.memoryOutputTokens())
	if err != nil || text == "" {
		return
	}
	c.harvestMemory(sess, text)
	block := c.scheduleSetBlock(sess.ID)
	text = appendScheduleSet(text, block)
	merged := sessionstore.Message{
		Role:    llm.RoleSystem,
		Content: "<memory>",
		Compaction: &sessionstore.CompactionInfo{
			Memory:     text,
			Seq:        len(sess.Messages),
			Tier:       nextTier,
			Generation: "young",
			Delivered:  delivered,
		},
	}
	first := indices[0]
	kept := sess.Messages[:0:0]
	for i, message := range sess.Messages {
		consumed := false
		for _, j := range indices {
			if i == j {
				consumed = true
				break
			}
		}
		if !consumed {
			kept = append(kept, message)
		}
	}
	out := append(kept[:first], append([]sessionstore.Message{merged}, kept[first:]...)...)
	// A merge only removes checkpoint markers, but a checkpoint can stand between
	// a turn and its results after an earlier fold cut through one. Sweep here for
	// the same reason the fold does: whatever produced the pairing, the request
	// is refused while it is broken.
	sess.Messages = refreshScheduleBlocks(dropOrphanToolResults(out), block)
	// The merge harvested the merged memories and removed checkpoint
	// markers ahead of the watermark; shift it by the markers removed
	// so it keeps naming the same turn. A zero watermark stays zero:
	// the dirty window then starts after the merged checkpoint.
	if sess.HarvestWatermark > first {
		sess.HarvestWatermark -= len(indices) - 1
		if sess.HarvestWatermark > len(sess.Messages) {
			sess.HarvestWatermark = len(sess.Messages)
		}
		if sess.HarvestWatermark < 0 {
			sess.HarvestWatermark = 0
		}
	}
	// A merge rewrites the front of the prompt, so it counts as a prefix rewrite
	// for the same reason a fold does: the next request re-bills everything after
	// the position it moved.
	sess.PrefixRewrites++
	c.recordFold(first, first+1, nextTier)
	// A merge leaves no hole in the transcript - the messages are all still
	// there - but the memories they produced are gone, folded into one. That is
	// the only thing this rewrite discards, so it is what gets retained. It used
	// to go to a fold file of its own, which was a second store holding a second
	// copy of the same history in a shape nothing could read back.
	absorbed := make([]string, 0, len(parts))
	for _, memory := range parts {
		absorbed = append(absorbed, redact.SecretsInText(memory))
	}
	c.storeMemory(sess.ID, MemoryEntry{
		Kind:     MemoryMerge,
		Privacy:  c.entryPrivacy(sess),
		Seq:      len(sess.Messages),
		At:       time.Now().UTC(),
		Memory:   text,
		Absorbed: absorbed,
		Stats:    memoryStats(sess, len(sess.Messages)),
	})
}

// harvestMemory stores the summary's worth-remembering bullets as typed
// claims. The session model authored them in the same pass that wrote
// the summary, so this is a deterministic parse, not another model
// call and not cue-word guessing over the transcript. A harvest
// failure never fails the fold: the checkpoint still stands, and the
// bullets remain in it for the next fold or a backfill to read.
func (c *Compactor) harvestMemory(sess *sessionstore.Session, memory string) {
	claimsPath := c.ClaimsFile
	if claimsPath == "" {
		claimsPath = config.ClaimsFile()
	}
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	written, err := HarvestMemoryClaims(claimsPath, sessionID, c.entryPrivacy(sess), memory)
	if err != nil {
		c.logf("compaction: memory harvest failed: %v", err)
		return
	}
	if written > 0 {
		c.logf("compaction: memory harvest wrote %d claim(s) session=%s", written, sessionID)
	}
}

// entryPrivacy resolves the privacy stamp for a stored entry: the
// compactor's configured scope wins, then the session's stamp, then
// owner. A group fold must never land owner-private where a later group
// run cannot see it, nor shared where everyone can.
func (c *Compactor) entryPrivacy(sess *sessionstore.Session) string {
	if c.PrivacyScope != "" {
		return c.PrivacyScope
	}
	if sess != nil && sess.Scope != "" {
		return sess.Scope
	}
	return "owner"
}

// mergeOldestPair is the degradation path for a consolidation fold that could
// not write its memory: it merges the two oldest checkpoints into one
// validated block, so the chain the next attempt replays is one pair smaller
// and the fold can run as a plain carry. A merge that fails is a no-op and
// reports false; nothing about the session changes.
func (c *Compactor) mergeOldestPair(ctx context.Context, sess *sessionstore.Session) bool {
	before := 0
	var indices []int
	for i := range sess.Messages {
		if sess.Messages[i].Compaction == nil {
			continue
		}
		before++
		if len(indices) < 2 {
			indices = append(indices, i)
		}
	}
	if len(indices) < 2 {
		return false
	}
	c.mergeCheckpoints(ctx, sess, indices, 2)
	after := 0
	for i := range sess.Messages {
		if sess.Messages[i].Compaction != nil {
			after++
		}
	}
	return after == before-1
}

// dropOrphanToolResults removes any tool result whose call is not on the wire.
//
// A tool_result names the tool_use that produced it, and an endpoint that
// validates the pairing refuses the whole request when the name has nothing to
// match: "tool_use_id found in tool_result blocks". Every rewrite of the history
// is a chance to produce one, so each runs through here rather than trusting
// the cut that preceded it. It is also what repairs a session already damaged
// on disk, which folding alone cannot do: the bad pair is stored, not cut.
//
// A result is kept only when the assistant turn declaring its call is present
// and stands earlier in the list. Everything else is dropped, because the
// alternative - keeping it and being refused - costs the turn either way.
func dropOrphanToolResults(messages []sessionstore.Message) []sessionstore.Message {
	declared := make(map[string]bool)
	out := make([]sessionstore.Message, 0, len(messages))
	for _, message := range messages {
		isResult := message.Role == llm.RoleTool && message.ToolCallID != ""
		if isResult && !declared[message.ToolCallID] {
			continue
		}
		out = append(out, message)
		for _, call := range message.AllToolCalls() {
			if call.ID != "" {
				declared[call.ID] = true
			}
		}
	}
	return out
}

// FoldOutcome names why Compact returned false. The bool alone could not carry
// this: four stops returned the same (false, nil), so "nothing to fold" and
// "cooldown after a failure" and "the memory writer returned nothing" were one value.
type FoldOutcome string

const (
	// FoldDone is the only outcome that means the history was rewritten.
	FoldDone FoldOutcome = "folded"
	// FoldCooldown is a previous memory failed and the cooldown has not elapsed.
	FoldCooldown FoldOutcome = "cooldown_after_failure"
	// FoldNothingToFold means the selection left no head to writeMemory.
	FoldNothingToFold FoldOutcome = "nothing_to_fold"
	// FoldFailed means the memory writer or the rewrite returned an error. An empty
	// memory lands here too, because writeMemory validates its own output and
	// rejects empty text, so it arrives as an error rather than as an empty
	// string.
	FoldFailed FoldOutcome = "failed"
	// FoldInterrupted means the fold lost its own context mid-write: the run
	// that fired it ended, or a newer message preempted the idle fold. The
	// memory writer is not broken, so no cooldown arms and the next idle
	// attempt runs at once. Distinct from FoldCooldown, which reports that a
	// real failure is still benching compaction.
	FoldInterrupted FoldOutcome = "interrupted_by_cancel"
)

// logf forwards to Logf when one is set.
func (c *Compactor) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

// Compact folds the head of the conversation into a memory, records why it
// returned false, and logs one line either way.
//
// The logging lives in this wrapper rather than at the exits so that a stop
// added later is reported without anyone remembering to add a line for it. That
// is the failure this replaces: four exits reported nothing, and the whole
// subsystem logged nothing at all.
func (c *Compactor) Compact(ctx context.Context, sess *sessionstore.Session) (bool, error) {
	before := len(sess.Messages)
	reportedBefore := c.ReportedContext(sess)
	growthBefore := c.growthSinceCheckpoint(sess)
	limit := c.contextLimit()
	ok, err := c.compact(ctx, sess)
	// Compaction hangs off a checkpoint Message, not off the Session, so the
	// newest one is found by walking the transcript rather than off sess.
	memory, memories := 0, 0
	for i := len(sess.Messages) - 1; i >= 0; i-- {
		if sess.Messages[i].Compaction == nil {
			continue
		}
		memories++
		if memory == 0 {
			memory = len(sess.Messages[i].Compaction.Memory)
		}
	}
	c.logf("compaction: outcome=%s ok=%v err=%v messages=%d->%d memory_chars=%d checkpoints=%d prompt_tokens=%d reported=%d limit=%d growth=%d fit_reported=%d fit_margin=%d mem_output=%d",
		c.LastOutcome, ok, err, before, len(sess.Messages), memory, memories, c.LastPromptTokens,
		reportedBefore, limit, growthBefore, c.LastFitReported, c.LastFitMargin, c.LastFitMemOutput)
	return ok, err
}

// FoldNow folds immediately, bypassing the memory-failure cooldown.
// Degradation and overflow callers use it: the fold is the repair, and
// a cooldown armed by an earlier writer failure must not bench the one
// mechanism that shrinks the context. Callers bound their attempts.
func (c *Compactor) FoldNow(ctx context.Context, sess *sessionstore.Session) (bool, error) {
	c.failureMu.Lock()
	c.lastFailure = time.Time{}
	c.failureMu.Unlock()
	return c.Compact(ctx, sess)
}

func (c *Compactor) compact(ctx context.Context, sess *sessionstore.Session) (bool, error) {
	c.LastPromptTokens = 0
	c.LastFitReported = -1
	c.LastFitMargin = -1
	c.LastFitMemOutput = c.memoryOutputTokens()
	c.LastOutcome = FoldCooldown
	if !c.attemptAllowed() {
		return false, nil
	}
	// Standing checkpoints ahead of the live turns. Once the chain reaches
	// MaxCheckpointChain the
	// fold this compaction writes consolidates the chain itself: its instruction
	// says so (writeMemoryInBand appends the consolidation clause whenever the
	// prefix it replays stands over this many checkpoints) and the fold write
	// below drops the standings from the head, so no separate merge request runs
	// and the one rewrite the fold pays for covers the roll too.
	standing := 0
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			standing++
		}
	}
	rollDue := standing >= MaxCheckpointChain
	keepTokens := c.Settings.Keep.Tokens
	if keepTokens == 0 {
		keepTokens = DefaultKeepTokens
	}
	var previousMemory string
	latestCompaction := -1
	var systemMessage *sessionstore.Message
	for i, message := range sess.Messages {
		if message.Compaction != nil {
			previousMemory = message.Compaction.Memory
			latestCompaction = i
		}
		if systemMessage == nil && message.Compaction == nil && message.Role == llm.RoleSystem {
			copy := message
			systemMessage = &copy
		}
	}
	// What the standing checkpoints say the model has been told, read here while
	// the tool results carrying those notes are still on the wire. The same walk
	// that read previousMemory reads this, because a set kept anywhere else is
	// a second answer to the same question that goes stale quietly.
	previousDelivered := sess.CheckpointDelivered()
	candidate := sess.Messages
	offset := 0
	if latestCompaction >= 0 {
		offset = latestCompaction + 1
		candidate = sess.Messages[offset:]
	}
	// The token budget converts to bytes at the candidate's own
	// bytes-per-token ratio: budget = keepTokens * candidateBytes /
	// reportedContext. That ratio breaks when the candidate carries a
	// giant step the provider has not reported yet, inflating the byte
	// budget with it, so the budget is capped at four bytes per kept
	// token, which is also the absolute hard cap the tail may never
	// exceed. With no provider report, the context limit is the basis,
	// preserving manual-fold share semantics on small sessions.
	keepBasis := c.ReportedContext(sess)
	if keepBasis <= 0 {
		keepBasis = c.contextLimit()
	}
	candidateBytes := 0
	for _, message := range candidate {
		candidateBytes += storedBytes(message)
	}
	hardCapBytes := float64(keepTokens * 4)
	budgetBytes := float64(keepTokens) * float64(candidateBytes) / float64(keepBasis)
	if budgetBytes > hardCapBytes {
		budgetBytes = hardCapBytes
	}
	// The head folds whole and the tail is the fixed keep budget of newest
	// whole steps. There is no middle: history older than the tail becomes
	// the summary, so a fold always shrinks a marathon instead of stacking
	// a summary atop an untouched exchange.
	headMessages, recentMessages, stubbed := selectMessageUnitsWithStubs(candidate, budgetBytes, hardCapBytes)
	c.LastOutcome = FoldNothingToFold
	if len(headMessages) == 0 && len(stubbed) > 0 {
		// Nothing to summarize, but the tail alone broke the hard cap
		// and its oversized results were stubbed. Apply the stubs in
		// place and archive the originals; no checkpoint is written,
		// because there is no folded history for a memory to cover.
		return c.applyStubOnlyFold(sess, stubbed, previousMemory)
	}
	if len(headMessages) == 0 && previousMemory == "" {
		return false, nil
	}
	foldMessages := headMessages
	if len(foldMessages) == 0 {
		return false, nil
	}
	// Stubbed tail originals archive with the discarded head: the live
	// tail keeps only the outcome line, so the fold record is where the
	// exact output survives.
	archivedMessages := foldMessages
	var stubOriginals []sessionstore.Message
	if len(stubbed) > 0 {
		archivedMessages = make([]sessionstore.Message, 0, len(foldMessages)+len(stubbed))
		archivedMessages = append(archivedMessages, foldMessages...)
		for _, pair := range stubbed {
			archivedMessages = append(archivedMessages, pair.original)
			stubOriginals = append(stubOriginals, pair.original)
		}
	}
	// The ledger range is the pre compact span the fold covered, from the first
	// folded message through the last one. System and checkpoint markers occupy
	// candidate slots but are never folded, so they are skipped while walking.
	start := offset
	end := offset
	next := 0
	for i, message := range candidate {
		if message.Compaction != nil || message.Role == llm.RoleSystem {
			continue
		}
		if next < len(foldMessages) {
			if next == 0 {
				start = offset + i
			}
			end = offset + i + 1
			next++
		}
	}
	// Write the fold's memory by replaying the live request's own prefix. The stored
	// head through end IS the prefix the last accepted request rendered, so the
	// memory writer shares its positions instead of reciting an imaginary session:
	// the cache already covers system, schema and the standing checkpoints, and
	// only the appended instruction reads fresh. The prior memory rides along
	// inside the head, so its unresolved items are still carried forward. The
	// retained tail is dropped because scope beyond the fold must not be
	// folded. Usage stays on the copies so the fit check reads the
	// provider-reported size of this prefix as last accepted.
	memoryOutput := c.memoryOutputTokens()
	// Clone the full session header, truncate only Messages. A bare
	// session rendered no user block, freshly rendered bond and
	// environment instead of the pinned snapshots, and served the live
	// catalogue instead of the frozen window, so the fold request
	// diverged from the live prefix it was meant to replay from cache.
	// Transient forbids saving this truncated copy over the record.
	foldCopy := *sess
	foldCopy.Transient = true
	foldCopy.Messages = append([]sessionstore.Message(nil), sess.Messages[:end]...)
	foldCopy.Operations = append([]sessionstore.Operation(nil), sess.Operations...)
	foldSession := &foldCopy
	// A roll must dissolve the standing chain into this one memory, so it
	// writes for more than a plain fold. writeMemoryInBand decides the clause
	// from the same session below, so the budget and the instruction stay in
	// agreement: both fire when the prefix stands at MaxCheckpointChain or over.
	rollStandings := 0
	for _, message := range foldSession.Messages {
		if message.Compaction != nil {
			rollStandings++
		}
	}
	if rollStandings >= MaxCheckpointChain {
		memoryOutput = MemoryRollOutputTokens
	}
	text, err := c.writeMemory(ctx, foldSession, memoryOutput)
	if err != nil {
		// A consolidation that cannot write its memory is the permanent
		// lockout shape: the chain stands over the cap, every later compaction
		// replays the same over-large consolidation, and nothing shrinks the
		// chain while the cooldown holds. Before recording the failure, merge
		// the two oldest checkpoints into one validated block; a chain one
		// pair smaller folds as a plain carry, and a merge that fails changes
		// nothing.
		if rollDue && c.mergeOldestPair(ctx, sess) {
			return c.compact(ctx, sess)
		}
		// A canceled stream is an interrupted fold, not a broken memory
		// writer: the idle fold lost its context to the run that preempted
		// it. Arming the cooldown here benches compaction for five minutes
		// through exactly the active stretch that needs it (the 2026-12-03
		// box log armed cooldown_after_failure on "read provider stream:
		// context canceled" while the session kept writing), so the
		// interruption is recorded and the next idle attempt runs at once.
		// A real provider failure keeps the cooldown exactly as before.
		if interruptedFold(err, ctx) {
			c.LastOutcome = FoldInterrupted
			return false, err
		}
		c.noteMemoryFailure()
		c.LastOutcome = FoldFailed
		return false, err
	}
	// validateMemory already rejects empty text inside writeMemory, so this is a
	// guard rather than a live path. It stays because a fold must never report
	// success having kept nothing, and it reports FoldFailed because that is
	// what an empty memory means everywhere else.
	if text == "" {
		c.LastOutcome = FoldFailed
		return false, nil
	}
	// The session authored the harvest bullets knowing what happened;
	// storing them now is what feeds the hot-delta overlay in other
	// sessions and bond consolidation on its next sweep.
	c.harvestMemory(sess, text)
	// Recorded file operations ride the one rewrite this fold already pays
	// for: appending them here costs no extra prefix shift, and every copy of
	// the memory below carries the same facts.
	paths, readSet, writeSet := SessionRecordedFiles(sess)
	text = AppendRecorded(stripScheduleSet(text), paths, readSet, writeSet)
	// The memory is the only surviving account of this stretch, and without the
	// discarded messages there is no way to check that account later. It is
	// written below, once the new transcript exists, so the entry can say what
	// the fold turned the session into as well as what it removed.
	if c.Learn != nil {
		c.Learn(ctx, sess.ID, redactMemoryMessages(archivedMessages), text)
	}
	// The schedule snapshot rides the checkpoint this fold writes, on the
	// normal path and not only on a chain merge: a fold that dropped the
	// jobs this session set would leave the agent denying its own
	// follow-ups. It is appended after Learn, because a job list is not
	// a preference to mine, and stripInjectedRecall keeps it out of the
	// stored memory, where it would go stale in the index.
	block := c.scheduleSetBlock(sess.ID)
	text = appendScheduleSet(text, block)
	var newMessages []sessionstore.Message
	if rollDue {
		// The chain is being consolidated into the new checkpoint below, so the
		// head keeps only its system messages and every standing checkpoint
		// leaves exactly when the instruction that just succeeded promised they
		// would. The delivered ids need nothing here: carry unions the
		// standings' sets that were read over the unrewritten session above.
		// System here means the platform prompt, not the checkpoint markers:
		// a marker is a system-role message too, and read without this skip
		// the collapse re-writes the chain it was told to dissolve.
		for _, message := range sess.Messages[:offset] {
			if message.Compaction != nil {
				continue
			}
			if message.Role == llm.RoleSystem {
				newMessages = append(newMessages, message)
			}
		}
	} else if offset > 0 {
		newMessages = append(newMessages, sess.Messages[:offset]...)
	} else if systemMessage != nil {
		newMessages = append(newMessages, *systemMessage)
	}
	newMessages = append(newMessages, sessionstore.Message{
		Role:    llm.RoleSystem,
		Content: "<memory>",
		Compaction: &sessionstore.CompactionInfo{
			Memory:     text,
			Seq:        len(sess.Messages),
			Tier:       1,
			Generation: "young",
			Delivered:  c.carry(sess, previousDelivered),
		},
	})
	// User turns from the folded span ride the live context capped: every
	// operator message in the range is re-appended right after the
	// checkpoint at maxLiveUserChars runes, so no user turn vanishes at the
	// fold and none re-bloats the request. A system header frames them as
	// history, not new instructions. The stored memory head still carries
	// the span at the full memory keeps for recall.
	if capped := cappedUserMessages(sess.Messages, start, end); len(capped) > 0 {
		if len(capped) > maxLiveUserMessages {
			capped = capped[len(capped)-maxLiveUserMessages:]
		}
		newMessages = append(newMessages, sessionstore.Message{
			Role:    llm.RoleSystem,
			Content: cappedUserHeader,
		})
		newMessages = append(newMessages, capped...)
	}
	// Where the retained tail starts in the rewritten transcript,
	// read here while the counts are exact: the orphan sweep below
	// only removes tool results, and none stand ahead of the tail, so
	// this index survives it.
	retainedTailStart := len(newMessages)
	newMessages = append(newMessages, recentMessages...)
	newMessages = dropOrphanToolResults(newMessages)
	// Standing checkpoints kept from before the fold carry their own
	// snapshots; only the fresh one on the newest checkpoint stays.
	newMessages = refreshScheduleBlocks(newMessages, block)
	// The fold harvested the head it replaced, so the micro-harvest
	// watermark re-anchors behind the new checkpoint: the retained
	// tail is still dirty unless a flush had already covered the
	// whole pre-fold transcript, in which case it stays covered.
	fullyHarvested := len(sess.Messages) > 0 && sess.HarvestWatermark >= len(sess.Messages)
	sess.Messages = newMessages
	sess.HarvestWatermark = foldHarvestWatermark(newMessages, retainedTailStart, fullyHarvested)
	sess.HarvestRetryAfter = nil
	pruneRunHistory(sess)
	// A fold is the one rewrite an epoch pays for: everything from the checkpoint
	// onward is re-billed at full price on the next request, which is why the
	// pointerize boundary is tied to the checkpoint rather than to the turn.
	sess.PrefixRewrites++
	c.recordFold(start, end, 1)
	// One store, one write, everything the fold produced: the discarded messages
	// verbatim, the memory that replaced them, and what the turn cost. This
	// used to also write a fold file holding a lossy flattening of the same
	// messages, so every fold stored its discarded head twice.
	stats := memoryStats(sess, len(sess.Messages))
	stats.MessagesAfter = len(newMessages)
	c.storeMemory(sess.ID, MemoryEntry{
		Kind:      MemoryFold,
		Privacy:   c.entryPrivacy(sess),
		Seq:       len(sess.Messages),
		At:        time.Now().UTC(),
		Memory:    text,
		Discarded: foldMessages,
		Stubbed:   stubOriginals,
		Stats:     stats,
	})
	c.LastOutcome = FoldDone
	return true, nil
}

// applyStubOnlyFold applies outcome stubs when the retained tail alone
// broke the hard cap and no head history exists to summarize. Stubs
// replace their originals in place, matched by call id and exact
// original body, and the originals archive in the memory store under
// the standing memory. No checkpoint is written.
func (c *Compactor) applyStubOnlyFold(sess *sessionstore.Session, stubbed []stubbedResult, previousMemory string) (bool, error) {
	messages := make([]sessionstore.Message, len(sess.Messages))
	copy(messages, sess.Messages)
	originals := make([]sessionstore.Message, 0, len(stubbed))
	for _, pair := range stubbed {
		applied := false
		for i, message := range messages {
			if message.Role == llm.RoleTool &&
				message.ToolCallID == pair.original.ToolCallID &&
				message.ToolResult == pair.original.ToolResult {
				messages[i] = pair.stub
				applied = true
				break
			}
		}
		if !applied {
			return false, nil
		}
		originals = append(originals, pair.original)
	}
	sess.Messages = messages
	sess.PrefixRewrites++
	stats := memoryStats(sess, len(sess.Messages))
	stats.MessagesAfter = len(messages)
	c.storeMemory(sess.ID, MemoryEntry{
		Kind:    MemoryFold,
		Privacy: c.entryPrivacy(sess),
		Seq:     len(sess.Messages),
		At:      time.Now().UTC(),
		Memory:  previousMemory,
		Stubbed: originals,
		Stats:   stats,
	})
	c.LastOutcome = FoldDone
	return true, nil
}

// runHistoryKeep is how much run and operation history a fold keeps. Everything
// older goes to the memory of record: folds write their turn there, status
// surfaces read only recent runs, and old entries were being re-marshaled on
// every save for nothing. Eight hundred kilobytes of operations and sixty-seven
// kilobytes of runs rode along in every save of a long session.
const (
	runKeep = 25
	opKeep  = 50
)

// pruneRunHistory keeps the most recent runs and operations. The newest run
// must survive intact: status derivation and the memory's cost attribution
// both read it.
func pruneRunHistory(sess *sessionstore.Session) {
	if sess == nil {
		return
	}
	if len(sess.Runs) > runKeep {
		cut := len(sess.Runs) - runKeep
		// The dropped head leaves its totals behind first: runs, tokens and
		// spend fold into the session's Lifetime block, so the board's
		// headline numbers never shrink when the window rolls.
		sess.FoldRuns(sess.Runs[:cut])
		sess.Runs = append([]sessionstore.Run(nil), sess.Runs[cut:]...)
	}
	pruneRunEventsAndAttempts(sess)
	if len(sess.Operations) > opKeep {
		// The dropped head leaves with its recorded file paths merged into
		// the session's persisted sets first, so the grounding a fold appends
		// stays cumulative instead of shrinking to the kept tail's files.
		cut := len(sess.Operations) - opKeep
		mergeRecordedInto(sess, sess.Operations[:cut])
		sess.FoldOps(sess.Operations[:cut])
		sess.Operations = append([]sessionstore.Operation(nil), sess.Operations[cut:]...)
	}
}

// attemptKeep bounds terminal attempts kept at a fold, matching the
// operation window. Pending and blocked attempts are never pruned:
// they are open lineage, not history.
const attemptKeep = 50

// pruneRunEventsAndAttempts drops the lifecycle records of runs the
// fold is about to prune, and terminal attempts past the keep window.
// RunEvents and Attempts used to grow without bound, inflating every
// header marshal, gzip and load for the life of the session. Events
// for kept runs survive whole, so restart projection for any run
// still in the window is unchanged; the newest run is always kept,
// so the live run's events and its pending attempt survive a fold
// that lands mid-run.
func pruneRunEventsAndAttempts(sess *sessionstore.Session) {
	keptRuns := make(map[string]bool, len(sess.Runs))
	start := 0
	if len(sess.Runs) > runKeep {
		start = len(sess.Runs) - runKeep
	}
	for _, run := range sess.Runs[start:] {
		keptRuns[run.ID] = true
	}
	if len(sess.RunEvents) > 0 {
		events := sess.RunEvents[:0]
		for _, event := range sess.RunEvents {
			if keptRuns[event.RunID] {
				events = append(events, event)
			}
		}
		// Zero the tail so dropped events do not pin their strings.
		for i := len(events); i < len(sess.RunEvents); i++ {
			sess.RunEvents[i] = sessionstore.RunEvent{}
		}
		sess.RunEvents = events
	}
	if len(sess.Attempts) > attemptKeep {
		terminal := 0
		for _, attempt := range sess.Attempts {
			if attempt.Outcome != sessionstore.OutcomePending && attempt.Outcome != sessionstore.OutcomeBlocked {
				terminal++
			}
		}
		drop := terminal - attemptKeep
		if drop > 0 {
			attempts := sess.Attempts[:0]
			for _, attempt := range sess.Attempts {
				open := attempt.Outcome == sessionstore.OutcomePending || attempt.Outcome == sessionstore.OutcomeBlocked
				if !open && drop > 0 && !keptRuns[attempt.RunID] {
					drop--
					continue
				}
				attempts = append(attempts, attempt)
			}
			for i := len(attempts); i < len(sess.Attempts); i++ {
				sess.Attempts[i] = sessionstore.Attempt{}
			}
			sess.Attempts = attempts
		}
	}
}

// carry asks the owner which delivered ids this checkpoint keeps.
//
// It is asked here, at the instant the fold is written, while the discarded
// head is still on the wire and the session's own delivered list still stands:
// that is the only moment at which "what was the model told, and does it still
// hold" is answerable at all. Afterwards the fold has already deleted the tool
// results that were the only copies, and an owner asking then would be reading
// its own guess back.
func (c *Compactor) carry(sess *sessionstore.Session, previous []string) []string {
	if c.Carry == nil {
		return previous
	}
	return c.Carry(sess, previous)
}

// appendUnique appends ids, dropping blanks and repeats in first-seen order, so
// the same input always writes the same set to the session file.
func appendUnique(dst []string, ids ...string) []string {
	seen := make(map[string]bool, len(dst)+len(ids))
	for _, id := range dst {
		seen[id] = true
	}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		dst = append(dst, id)
	}
	return dst
}

// writeMemory produces a validated checkpoint from the agent's own request.
// It is the only memory writer: there is no fallback, because a fallback that
// re-serializes the conversation is a second answer to the same question that
// quietly goes stale, and this product already paid for that lesson once.
func (c *Compactor) writeMemory(ctx context.Context, sess *sessionstore.Session, memoryOutput int) (string, error) {
	if c.LiveRequest == nil {
		return "", fmt.Errorf("compaction has no live request to writeMemory over")
	}
	return c.writeMemoryInBand(ctx, sess, memoryOutput)
}

// writeMemoryInBand asks the agent, on its own request, to writeMemory itself.
//
// The instruction is appended to the request the agent would have been sent and
// to nothing else: it is never written to the session. Writing it there would
// leave "produce a compaction" as the last thing the model reads on every later
// turn.
//
// A reply that calls a tool fails the attempt rather than being reported as a
// memory. Compaction runs outside the tool loop, so nothing here can execute
// the call, and an answer of [tool_use] is the model refusing to stop work,
// which is the one way this variant is expected to go wrong. The Messages API
// has no tool_choice "none": a value that maps to nil leaves tools in the
// request with no tool_choice, which every endpoint reads as "auto" and
// therefore permits. On this transport a re-ask is the only enforcement
// available.
func (c *Compactor) writeMemoryInBand(ctx context.Context, sess *sessionstore.Session, memoryOutput int) (string, error) {
	// The prefix rides on a request the provider has just accepted, so the
	// fit question is answered from the provider's own count for this prefix:
	// the last post-checkpoint ContextTokens reported for it. No local
	// estimate is substituted, and the appended instruction is not sized
	// locally either; the memory output budget is the room reserved here.
	// When the provider has reported no size for this session the check
	// cannot refuse on a guess: the write is attempted and the provider
	// arbitrates. Either way a checkpoint is written only from the validated
	// reply, never faked from a conversation that was not sent.
	if c.LiveRequest == nil {
		return "", fmt.Errorf("compaction has no live request to writeMemory over")
	}
	locked := c.lockedContext(sess.ID)
	size := c.ReportedContext(sess)
	c.LastFitReported = size
	c.LastFitMemOutput = memoryOutput
	if size > 0 {
		c.LastFitMargin = c.contextLimit() - size - memoryOutput
	} else {
		c.LastFitMargin = -1
	}
	if size > 0 && c.contextLimit()-size < memoryOutput {
		return "", fmt.Errorf("the context cannot carry a memory")
	}
	// Standing checkpoints in the prefix this writeMemory replays. At
	// MaxCheckpointChain or over, the fold that wins this memory also removes them, so
	// every attempt is instructed to consolidate rather than carry forward. The
	// merge path's session is one plain user message with no checkpoint markers
	// and so counts zero here, which leaves it unaffected.
	standingCheckpoints := 0
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			standingCheckpoints++
		}
	}
	var lastErr error
	truncated := false
	for attempt := 1; attempt <= memoryAttempts; attempt++ {
		instruction := compactionInstruction(attempt, lastErr, locked)
		// A provider output cap below the memory budget limits how
		// detailed the brief can be. Name the real limit so the writer
		// aims inside it instead of running out of room mid-heading on
		// every attempt.
		if memoryOutput < MemoryOutputTokens {
			instruction += fmt.Sprintf("\n\nKeep this reply under %d characters in total. Keep every heading, cut the least important detail first, and finish inside the limit.", memoryOutput*3)
		}
		if truncated {
			instruction += "\n\nThat last reply ran out of room and was cut off. Write a much shorter brief this time, at most half as long, keep every heading, and cut the least important detail first."
		}
		if standingCheckpoints >= MaxCheckpointChain {
			instruction += "\n\n" + consolidationClause()
		}
		request := c.LiveRequest(ctx, sess)
		request.Messages = append(append(make([]llm.Item, 0, len(request.Messages)+1), request.Messages...),
			llm.Item{Kind: "text", Role: llm.RoleUser, Text: instruction})
		// The instruction is a per-attempt ephemeral suffix: it changes with
		// the attempt number and the last error, so the conversation
		// breakpoint must sit below it.
		request.EphemeralTailCount++
		request.ToolChoice = "none"
		request.MaxTokens = memoryOutput
		// A memory is not deliberation, and a reply produced under thinking
		// would have to carry its thinking blocks back on the next request.
		request.Reason = ""
		text, calledTool, finishReason, usage, err := c.streamMemory(ctx, request)
		c.LastPromptTokens = usage.InputTokens + usage.CachedInputTokens + usage.CacheWriteTokens
		if err != nil {
			return "", err
		}
		if finishReason == "length" {
			truncated = true
			lastErr = fmt.Errorf("the brief ran out of room and was cut off")
			continue
		}
		if calledTool {
			lastErr = fmt.Errorf("the reply called a tool instead of writing the brief")
			continue
		}
		if err := validateMemory(text, locked); err != nil {
			lastErr = err
			continue
		}
		// The memory replaces the discarded head everywhere: checkpoint,
		// retained archive, index and the Learn hook. A credential the
		// writer copied out of the transcript must not survive in any
		// of them, so it is scrubbed here, once, before any copy.
		return redact.SecretsInText(text), nil
	}
	return "", lastErr
}

// streamMemory sends one memory write request and returns its text.
//
// A tool call in the reply is reported rather than executed. Nothing here can
// carry out work on the model's behalf, which is the property that makes it
// safe to send an agent a request asking it to stop working.
func (c *Compactor) streamMemory(ctx context.Context, request llm.StreamRequest) (string, bool, string, llm.UsageInfo, error) {
	var reply strings.Builder
	var usage llm.UsageInfo
	var calledTool bool
	var finishReason string
	client, err := c.client(ctx)
	if err != nil {
		return "", false, "", usage, err
	}
	err = client.Stream(ctx, request, func(delta llm.ProviderResponse) {
		if delta.Content != "" {
			reply.WriteString(delta.Content)
		}
		if len(delta.ToolCalls) > 0 {
			calledTool = true
		}
		if delta.FinishReason != "" {
			finishReason = llm.NormalizeFinishReason(delta.FinishReason)
		}
		if delta.Usage != nil {
			usage.Add(*delta.Usage)
			if c.OnUsage != nil {
				c.OnUsage(*delta.Usage)
			}
		}
	})
	if err != nil {
		return "", calledTool, finishReason, usage, err
	}
	return reply.String(), calledTool, finishReason, usage, nil
}

// client resolves the provider for this compaction. A compaction may run on a
// different model from the one producing the run, which is the whole reason
// ResolveModel exists.
//
// It does not re-read the transport for the flag. A resolution that swapped
// transports mid-run would have the trigger and the request disagreeing, which
// is worse than being one provider stale; the owner sets ReplaysReasoning from
// the provider it configured the compactor with.
func (c *Compactor) client(ctx context.Context) (*llm.StreamingClient, error) {
	modelConfig := c.LLM
	if c.ResolveModel != nil {
		resolved, err := c.ResolveModel(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve compaction provider: %w", err)
		}
		modelConfig = resolved
	}
	return llm.New(modelConfig), nil
}

func (c *Compactor) memoryOutputTokens() int {
	if c.MaxOutputTokens > 0 && c.MaxOutputTokens < MemoryOutputTokens {
		return c.MaxOutputTokens
	}
	return MemoryOutputTokens
}

// attemptAllowed reports whether a compaction may run now.
//
// The cooldown is on the whole compaction rather than on one path, so a session
// that cannot be written by either memory pass waits a fixed five minutes
// instead of paying for it on every turn.
func (c *Compactor) attemptAllowed() bool {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()
	if c.lastFailure.IsZero() {
		return true
	}
	return time.Since(c.lastFailure) >= memoryCooldown
}

func (c *Compactor) noteMemoryFailure() {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()
	c.lastFailure = time.Now()
}

// interruptedFold reports whether err and ctx describe a fold whose own
// context went away, rather than a memory write that failed on its merits. A
// canceled provider stream unwraps through the StreamError wrapper, so the
// check sees the cancel through "read provider stream: context canceled"; an
// already-canceled context is the same case without the wrapper.
func interruptedFold(err error, ctx context.Context) bool {
	return errors.Is(err, context.Canceled) || ctx.Err() != nil
}

// ChainLearn returns one hook that runs both, in order.
//
// The Compactor carries a single Learn slot, and memory extraction already
// holds it. Rather than widen the field to a slice and touch every reader for
// a second consumer, each learner takes its turn through this. A nil hook is
// skipped, so a caller wires whichever features are configured without
// checking the other's state.
//
// Learn is called SYNCHRONOUSLY, inside the compaction that produced the
// checkpoint, before the rewritten session is assembled. A hook therefore
// delays the run that triggered compaction, and its cost is per compaction, not
// per turn. That was previously documented here as "off the hot path", which
// was wrong and cost a stalled run before it was noticed.
//
// Consequence for a caller adding a second learner: keep it cheap or hand it
// off to its own goroutine. Memory extraction is one model call and stays
// inline; the log writer is cheap and stays inline.
//
// A hook that fails must not fail the turnover: each of these logs and returns.
// Order is memory extraction and then the memory-log memory, because the log
// reads the same checkpoint and neither one's result feeds the other.
func ChainLearn(first, second func(context.Context, string, []sessionstore.Message, string)) func(context.Context, string, []sessionstore.Message, string) {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return func(ctx context.Context, sessionID string, discarded []sessionstore.Message, memory string) {
		first(ctx, sessionID, discarded, memory)
		second(ctx, sessionID, discarded, memory)
	}
}
