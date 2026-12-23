package contextbuilder

import (
	"fmt"
	"path/filepath"
	"strings"

	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// PruneResult reports what was cut when building context.
type PruneResult struct {
	OmittedMessages []int // indices dropped from the front
	TruncatedText   bool  // whether the current message was truncated
	TokensUsed      int   // estimated tokens used
	TokensRemaining int   // tokens left for the model
}

// Request is the prepared payload for the LLM provider.
type Request struct {
	Messages []llm.Item
	Usage    PruneResult
}

// Builder incrementally assembles messages from a session.
type Builder struct {
	sess   *sessionstore.Session
	prompt string // system prompt
	pinned []llm.Item
}

func New(sess *sessionstore.Session, systemPrompt string) *Builder {
	return &Builder{
		sess:   sess,
		prompt: systemPrompt,
	}
}

func (b *Builder) Pinned(items ...llm.Item) {
	b.pinned = append(b.pinned, items...)
}

// Build returns the final Request with a system message prepended.
//
// The fallback here is the shared conservative default rather than a
// model-specific constant. A builder used without an explicit limit has no idea
// which model it is assembling for, and guessing a large window is how a small
// model ends up handed a prompt it cannot accept.
func (b *Builder) Build() Request {
	return b.BuildWithLimit(llm.FallbackContextWindow)
}

func (b *Builder) BuildWithLimit(limit int) Request {
	var req Request
	req.Messages = make([]llm.Item, 0, len(b.sess.Messages)+2)

	// system
	req.Messages = append(req.Messages, llm.Item{
		Kind: "text",
		Role: llm.RoleSystem,
		Text: b.prompt,
	})

	// pinned additions (e.g. references)
	req.Messages = append(req.Messages, b.pinned...)

	// conversation history - handle compaction messages as synthetic checkpoints
	// Mirrors soraacode agent/core/src/session/runner/to-llm-message.ts
	//
	// Tool results render exactly as stored. An oversized output already
	// carries its own spool head and path from the runner's cap, and the
	// compaction loop drops the range it folds.
	toolNames := make(map[string]string)
	for _, m := range b.sess.Messages {
		for _, call := range m.AllToolCalls() {
			if call.Name != "" {
				toolNames[call.ID] = call.Name
			}
		}
	}
	messages := b.sess.Messages
	// The newest user turn marks the current request. Images from turns before
	// it were already seen, and a request carrying any image is not served from
	// the provider's prefix cache at all, so replaying them would cost every
	// later turn its whole cached prefix.
	newestUser := -1
	for i, m := range messages {
		// Synthetic harness turns (budget notices, task reports) are not
		// the user's newest turn: counting them stubbed current-turn
		// tool images mid-run at their original position.
		if m.Role == llm.RoleUser && m.Compaction == nil && strings.TrimSpace(m.Content) != "" &&
			!instruction.IsSyntheticUserTurn(m.Content) {
			newestUser = i
		}
	}
	for i, m := range messages {
		if m.Compaction != nil {
			// Render compaction memory as the only marker block. Legacy
			// stored checkpoints render the same way; their old wrapper
			// never reaches the model again.
			req.Messages = append(req.Messages, llm.Item{
				Kind: "text",
				Role: llm.RoleUser,
				Text: fmt.Sprintf("<memory>%s</memory>", m.Compaction.Memory),
			})
			continue
		}
		role := m.Role
		if role == "" {
			role = llm.RoleUser
		}
		item := llm.Item{
			Kind: "text",
			Role: role,
			Text: m.Content,
		}
		if calls := m.AllToolCalls(); len(calls) > 0 {
			if len(calls) == 1 {
				args := calls[0].Args
				if repaired, changed := llm.RepairToolArgumentsJSON(args); changed {
					args = repaired
				}
				item.Kind = "tool_call"
				item.CallID = calls[0].ID
				item.Name = calls[0].Name
				item.Args = args
				item.ThoughtSignature = calls[0].ThoughtSignature
			} else {
				item.Kind = "tool_calls"
				item.ToolCalls = make([]llm.ToolCall, 0, len(calls))
				for _, call := range calls {
					args := call.Args
					if repaired, changed := llm.RepairToolArgumentsJSON(args); changed {
						args = repaired
					}
					item.ToolCalls = append(item.ToolCalls, llm.ToolCall{ID: call.ID, Name: call.Name, Args: args, ThoughtSignature: call.ThoughtSignature})
				}
			}
		}
		if m.ToolResultPresent || m.ToolResult != "" {
			item.Kind = "text"
			item.Role = llm.RoleTool
			item.CallID = m.ToolCallID
			item.Name = m.ToolName
			if item.Name == "" {
				item.Name = toolNames[m.ToolCallID]
			}
			// Sent verbatim. Capping a tool result is formatOutput's job, applied once
			// when the result is captured, which keeps the stored value stable
			// thereafter. Trimming here instead would re-cap an already-capped
			// result on every render, keep the head rather than the tail where
			// errors actually appear, and cost content for no cache benefit:
			// a pure function of the stored text is already byte-stable.
			item.Output = m.ToolResult
			if len(m.ToolImages) > 0 {
				if newestUser >= 0 && i < newestUser {
					if item.Output != "" {
						item.Output += "\n\n"
					}
					item.Output += seenImageNote(m.ToolImages)
				} else {
					item.Images = append([]string(nil), m.ToolImages...)
				}
			}
		}
		if item.Role == llm.RoleAssistant && (m.Reasoning != "" || len(m.ReasoningDetails) > 0) {
			item.Reason = m.Reasoning
			// Coalesced here as well as on write: a session recorded before the
			// merge kept one entry per streamed chunk, and every estimate of the
			// request charges these bytes. Measuring the raw history inflated a
			// 204k request to 1.1M and is what made the trim cut too deep.
			// The stored flag marks a message coalesced on write already, so
			// only a message that never went through a save pays for the
			// round-trip here.
			if m.ReasoningNormalized {
				item.ReasoningDetails = m.ReasoningDetails
			} else {
				item.ReasoningDetails = llm.NormalizeReasoningDetails(m.ReasoningDetails)
			}
		}
		req.Messages = append(req.Messages, item)
	}

	reported := reportedSize(b.sess)
	// Local floor keeps the trim decision sticky within an epoch: a
	// trimmed request reports a smaller size, and without the floor
	// the next assembly sent the full history again, oscillating
	// between trimmed and untrimmed prefixes. Reasoning bytes are
	// excluded: providers do not count stored reasoning the way they
	// count content, and including it fired the trim at a fraction of
	// the real window. TokensRemaining stays provider-reported only.
	effective := reported
	if local := localFloorBytes(req.Messages) / 4; local > effective {
		effective = local
	}
	if limit > 0 && effective > limit {
		scale := 0.0
		if total := itemBytes(req.Messages); total > 0 {
			scale = float64(effective) / float64(total)
		}
		req.Messages = trimCompleteTurns(req.Messages, limit, scale)
	}
	req.Usage = PruneResult{TokensRemaining: max(0, limit-reported)}
	return req
}

// reportedSize is the size of the last request the provider accepted for
// this session, after the newest checkpoint: its ContextTokens. It is the
// only token count a trim decision reads. Messages appended since that
// turn are not counted (nothing estimates them), and a session with no
// post-checkpoint provider report returns 0, meaning unknown: no trim
// decision is made on a guess.
func reportedSize(sess *sessionstore.Session) int {
	newest := -1
	for i, message := range sess.Messages {
		if message.Compaction != nil {
			newest = i
		}
	}
	for i := len(sess.Messages) - 1; i > newest; i-- {
		message := sess.Messages[i]
		if message.Role != llm.RoleAssistant {
			continue
		}
		if size := message.Usage.ContextTokens(); size > 0 {
			return size
		}
	}
	return 0
}

// itemBytes weighs rendered items by exact byte length. Reasoning details
// are excluded: on the gateway path behind the cannot-carry failure the
// provider counted none of them, and their byte weight swamped every
// proportion. Reasoning text is weighed like content. Byte weights are only
// ever used as proportions of a provider-reported total.
func itemBytes(items []llm.Item) int {
	total := 0
	for _, item := range items {
		total += len(item.Text) + len(item.Args) + len(item.Output) + len(item.CallID) + len(item.Name) + len(item.Reason)
		for _, call := range item.ToolCalls {
			total += len(call.ID) + len(call.Name) + len(call.Args)
		}
	}
	return total
}

// localFloorBytes weighs content, arguments, and tool output only.
func localFloorBytes(items []llm.Item) int {
	total := 0
	for _, item := range items {
		total += len(item.Text) + len(item.Args) + len(item.Output)
		for _, call := range item.ToolCalls {
			total += len(call.Args)
		}
	}
	return total
}

// trimCompleteTurns drops whole exchanges from the front until the request fits,
// never splitting a tool call from its result.
//
// scale is the provider-reported tokens per byte of the last accepted
// request. Candidate sizes are exact byte lengths scaled by it, so the cut
// is proportional to what the provider bills and nothing is estimated.
func trimCompleteTurns(items []llm.Item, limit int, scale float64) []llm.Item {
	measure := func(list []llm.Item) int {
		bytes := itemBytes(list)
		if bytes == 0 || scale <= 0 {
			return bytes
		}
		n := int(float64(bytes) * scale)
		if n < 1 {
			n = 1
		}
		return n
	}
	if limit <= 0 || measure(items) <= limit {
		return items
	}
	firstUser := len(items)
	for i, item := range items {
		if item.Kind == "text" && item.Role == llm.RoleUser {
			firstUser = i
			break
		}
	}
	if firstUser == len(items) {
		return items[:0]
	}
	// The trim must never spend the session's memory to buy its noise. Three
	// things sit above the cut: the system prompt and the pinned additions,
	// the first real user turn (the task itself), and everything up to and
	// including the newest <memory> block, the only copy of
	// everything the folds replaced. The checkpoint renders as a RoleUser
	// turn, so a naive first-user split makes it groups[0] and drops it
	// first under pressure, emptying the memory while the noisy tail kept.
	// The checkpoint sits above the cut unconditionally: it is the only
	// copy of everything the folds replaced, and it replaces more than it
	// weighs. The first real user turn joins it when the window can carry
	// it; a first turn too large for the window alone stays in the turn
	// stream, where the trim can drop it.
	boundary := firstUser - 1
	for i, item := range items {
		if item.Kind == "text" && item.Role == llm.RoleUser &&
			isMemoryBlock(item.Text) && i > boundary {
			boundary = i
		}
	}
	// A fold relocates the pinned opening user prompt directly behind the
	// newest checkpoint, so the checkpoint scan above leaves it as
	// groups[0]: the first turn dropped under pressure, exactly the task
	// the trim exists to protect. Promote the first real user turn after
	// the boundary into the prefix when the window can carry it — but only
	// when the prefix holds no real user turn of its own. A fold only
	// relocates the opening prompt after consuming everything before it,
	// so behind the checkpoint it is unambiguous; with a mid-history
	// checkpoint (older turns kept above it) the task already sits in the
	// prefix and the turn behind the checkpoint is ordinary conversation,
	// which the trim must stay free to drop. The decision is stable within
	// a run: the prefix items and the turn itself do not change between
	// requests, so the promotion never flip-flops against the provider's
	// cache prefix.
	hasRealUser := false
	for i := 0; i <= boundary && i < len(items); i++ {
		if items[i].Kind != "text" || items[i].Role != llm.RoleUser {
			continue
		}
		if isMemoryBlock(items[i].Text) || syntheticUserText(items[i].Text) {
			continue
		}
		hasRealUser = true
		break
	}
	if !hasRealUser {
		for i := boundary + 1; i < len(items); i++ {
			item := items[i]
			if item.Kind != "text" || item.Role != llm.RoleUser {
				continue
			}
			if isMemoryBlock(item.Text) || syntheticUserText(item.Text) {
				continue
			}
			if measure(items[:i+1]) <= limit {
				boundary = i
			}
			break
		}
	}
	prefix := append([]llm.Item(nil), items[:boundary+1]...)
	var groups [][]llm.Item
	var current []llm.Item
	for _, item := range items[boundary+1:] {
		if item.Kind == "text" && item.Role == llm.RoleUser && len(current) > 0 {
			groups = append(groups, current)
			current = nil
		}
		current = append(current, item)
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	total := measure(prefix)
	keepFrom := len(groups)
	for i := len(groups) - 1; i >= 0; i-- {
		groupTokens := measure(groups[i])
		if total+groupTokens > limit {
			if keepFrom == len(groups) {
				// Nothing fits whole. Returning the prefix alone used to be the
				// answer, and it produced a request with no user turn: the
				// provider rejects that with "messages must not be empty", the
				// run fails, and the next message trims identically, so the
				// session can never recover. Keeping the newest question with a
				// truncated body answers less of it, but answers.
				return newestQuestionOnly(prefix, groups, limit, scale, measure)
			}
			break
		}
		total += groupTokens
		keepFrom = i
	}
	result := append([]llm.Item(nil), prefix...)
	for i := keepFrom; i < len(groups); i++ {
		result = append(result, groups[i]...)
	}
	return result
}

// newestQuestionOnly keeps the latest user text and nothing else from a turn
// too large to send whole. Tool calls and results go with the rest of the turn:
// a result whose call was dropped is a request every transport rejects, and the
// bound is what keeps the request sendable at all.
// seenImageNote stands in for images from turns before the current request.
//
// A request carrying any image is not served from the provider's prefix cache
// at all (measured on subq: the same text+image request twice returns
// cached=0, while the text alone caches), so replaying an old screenshot costs
// every later turn its whole cached prefix. The note is deterministic and
// keeps the file name, so the model can re-read the file when it needs the
// pixels again.
func seenImageNote(paths []string) string {
	names := make([]string, 0, len(paths))
	for _, path := range paths {
		names = append(names, filepath.Base(path))
	}
	return fmt.Sprintf("[image from an earlier turn: %s - already shown, not re-sent. Re-read the file if you need to see it again.]", strings.Join(names, ", "))
}

func newestQuestionOnly(prefix []llm.Item, groups [][]llm.Item, limit int, scale float64, measure func([]llm.Item) int) []llm.Item {
	// The remaining provider budget converted back to a byte budget at the
	// same tokens-per-byte ratio the trim measures with, held to 90%.
	budget := 0
	if scale > 0 {
		budget = int(float64(limit-measure(prefix)-20) / scale * 0.9)
	}
	if budget < 160 {
		return prefix
	}
	for i := len(groups) - 1; i >= 0; i-- {
		for _, item := range groups[i] {
			if item.Kind != "text" || item.Role != llm.RoleUser || strings.TrimSpace(item.Text) == "" {
				continue
			}
			// A synthetic turn is the harness talking to itself, not the
			// user's question: collapsing the request to one reads as an
			// ask the user never made and answers nothing they said.
			if syntheticUserText(item.Text) {
				continue
			}
			item.Text = Truncate(item.Text, budget)
			item.Images = nil
			return append(prefix, item)
		}
	}
	return prefix
}

// isMemoryBlock reports whether a rendered turn is compaction memory.
// The legacy conversation-checkpoint wrapper stays recognised so sessions
// and transcripts recorded before the marker change still trim safely.
func isMemoryBlock(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "<memory>") ||
		strings.HasPrefix(t, "<conversation-checkpoint>")
}

// syntheticUserText reports whether a RoleUser turn was written by the
// harness rather than the person. The trim protects the first real ask, and
// a collapse that keeps "the last user text" must not keep one of these in
// its place. The one canonical list lives in harness/instruction; the fold
// and the trim must agree on it.
func syntheticUserText(text string) bool {
	return instruction.IsSyntheticUserTurn(text)
}

// Truncate cuts a string to maxChars, preserving complete lines if possible.
// Returns the truncated string and the byte length cut.
func Truncate(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	head := int(float64(maxChars) * 0.75)
	tail := maxChars - head
	if head > 0 && tail > 0 {
		return s[:head] + "...\n[truncated]\n..." + s[len(s)-tail:]
	}
	return s[:maxChars]
}

// Compact folds a slice of messages into a single memory item,
// reducing context when near the token limit.
func Compact(items []llm.Item, memory string) []llm.Item {
	memoryItem := llm.Item{
		Kind: "text",
		Role: llm.RoleSystem,
		Text: fmt.Sprintf("Earlier conversation memory:\n%s", Truncate(memory, 1000)),
	}
	return append([]llm.Item{memoryItem}, items[len(items)-5:]...)
}

// FormatMessagesIntoPrompt joins message texts with role labels.
func FormatMessagesIntoPrompt(items []llm.Item) string {
	var sb strings.Builder
	for _, item := range items {
		switch item.Role {
		case llm.RoleSystem:
			sb.WriteString(fmt.Sprintf("SYSTEM: %s\n", item.Text))
		case llm.RoleUser:
			sb.WriteString(fmt.Sprintf("USER: %s\n", item.Text))
		case llm.RoleAssistant:
			sb.WriteString(fmt.Sprintf("ASSISTANT: %s\n", item.Text))
		case llm.RoleTool:
			sb.WriteString(fmt.Sprintf("TOOL[%s]: %s\n", item.CallID, Truncate(item.Output, 2000)))
		default:
			if item.Kind == "tool_call" {
				sb.WriteString(fmt.Sprintf("ASSISTANT(tool_call %s): %s(%s)\n", item.Name, item.CallID, item.Args))
			}
		}
	}
	return sb.String()
}
