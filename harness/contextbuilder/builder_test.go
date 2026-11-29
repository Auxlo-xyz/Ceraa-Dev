package contextbuilder

import (
	"encoding/json"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func TestNewBuilder(t *testing.T) {
	sess := &sessionstore.Session{ID: "test"}
	b := New(sess, "system prompt")
	if b == nil {
		t.Fatal("expected non-nil builder")
	}
}

func TestBuildIncludesSystemPrompt(t *testing.T) {
	sess := &sessionstore.Session{ID: "test"}
	b := New(sess, "you are a helpful assistant")
	req := b.Build()
	if len(req.Messages) == 0 {
		t.Fatal("expected messages")
	}
	if req.Messages[0].Kind != "text" || req.Messages[0].Role != llm.RoleSystem {
		t.Fatalf("expected first message to be system, got %v", req.Messages[0])
	}
	if !strings.Contains(req.Messages[0].Text, "helpful") {
		t.Fatalf("expected system prompt in first message, got %q", req.Messages[0].Text)
	}
}

func TestBuildIncludesConversation(t *testing.T) {
	sess := &sessionstore.Session{
		ID: "test",
		Messages: []sessionstore.Message{
			{Role: llm.RoleUser, Content: "hello"},
		},
	}
	b := New(sess, "system prompt")
	req := b.Build()
	// system + user = 2 minimum
	if len(req.Messages) < 2 {
		t.Fatalf("expected at least 2 messages, got %d", len(req.Messages))
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser {
		t.Fatalf("expected last message to be user, got %v", last.Role)
	}
	if last.Text != "hello" {
		t.Fatalf("expected 'hello', got %q", last.Text)
	}
}

func TestBuildAttachesReasoningToAssistantMessage(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, Content: "The answer is ready.", Reasoning: "I checked the files."},
	}}
	messages := New(sess, "system").Build().Messages
	found := false
	for _, item := range messages {
		if item.Kind == "reasoning" {
			t.Fatalf("reasoning was emitted as a standalone item: %+v", messages)
		}
		if item.Role == llm.RoleAssistant && item.Text == "The answer is ready." {
			found = true
			if item.Reason != "I checked the files." {
				t.Fatalf("reasoning was not attached: %+v", item)
			}
		}
	}
	if !found {
		t.Fatalf("assistant message missing: %+v", messages)
	}
}

func TestBuildHandlesToolCalls(t *testing.T) {
	sess := &sessionstore.Session{
		ID: "test",
		Messages: []sessionstore.Message{
			{
				Role:     llm.RoleAssistant,
				ToolCall: &sessionstore.ToolCallRef{ID: "call_1", Name: "bash", Args: "{\"command\":\"ls\"}"},
			},
			{
				Role:       llm.RoleTool,
				ToolCallID: "call_1",
				ToolResult: "file1.txt\nfile2.txt",
			},
		},
	}
	b := New(sess, "system")
	req := b.Build()
	// system + assistant tool_call + tool result = 3
	if len(req.Messages) < 3 {
		t.Fatalf("expected at least 3 messages, got %d", len(req.Messages))
	}
	// Check tool call item
	foundCall := false
	foundResult := false
	for _, m := range req.Messages {
		if m.Kind == "tool_call" && m.Name == "bash" {
			foundCall = true
		}
		if m.Role == llm.RoleTool && m.Output == "file1.txt\nfile2.txt" {
			foundResult = true
			if m.Name != "bash" {
				t.Fatalf("tool result name = %q", m.Name)
			}
		}
	}
	if !foundCall {
		t.Fatal("expected tool_call message")
	}
	if !foundResult {
		t.Fatal("expected tool result message")
	}
}

func TestBuildPreservesToolResultImages(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "call_image", Name: "read", Args: `{}`}}},
		{Role: llm.RoleTool, ToolCallID: "call_image", ToolName: "read", ToolResult: "shot.jpg attached as an image.", ToolImages: []string{"/tmp/shot.jpg"}},
	}}
	req := New(sess, "system").Build()
	result := req.Messages[len(req.Messages)-1]
	if result.Role != llm.RoleTool || result.CallID != "call_image" {
		t.Fatalf("result = %+v, want tool result", result)
	}
	if len(result.Images) != 1 || result.Images[0] != "/tmp/shot.jpg" {
		t.Fatalf("images = %v, want the persisted image path", result.Images)
	}
}
func TestBuildPreservesEmptyToolResultWithPresenceMarker(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "call_empty", Name: "bash", Args: `{"command":"mkdir -p /tmp/example"}`}}},
		{Role: llm.RoleTool, ToolCallID: "call_empty", ToolName: "run", ToolResultPresent: true},
	}}
	req := New(sess, "system").Build()
	if len(req.Messages) < 3 {
		t.Fatalf("expected tool pair, got %d messages", len(req.Messages))
	}
	result := req.Messages[len(req.Messages)-1]
	if result.Role != llm.RoleTool || result.CallID != "call_empty" || result.Output != "" {
		t.Fatalf("empty tool result = %+v", result)
	}
}

func TestBuildWithLimitKeepsCompleteToolTurn(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: strings.Repeat("old ", 100)},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "old_call", Name: "read", Args: `{"path":"old"}`}}},
		{Role: llm.RoleTool, ToolCallID: "old_call", ToolResult: "old result"},
		{Role: llm.RoleUser, Content: "latest"},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "new_call", Name: "read", Args: `{"path":"new"}`}}},
		{Role: llm.RoleTool, ToolCallID: "new_call", ToolResult: "new result"},
	}}
	req := New(sess, "system").BuildWithLimit(80)
	if EstimateMessages(req.Messages) > 80 {
		t.Fatalf("request exceeds limit: %d", EstimateMessages(req.Messages))
	}
	foundCall := false
	for _, item := range req.Messages {
		if item.Kind == "tool_call" && item.CallID == "new_call" {
			foundCall = true
		}
		if item.Kind == "tool_call" && item.CallID == "old_call" {
			t.Fatal("old incomplete turn was retained")
		}
	}
	if !foundCall {
		t.Fatal("latest tool call was dropped")
	}
}

// A turn too large to send whole used to leave the prefix and nothing else, so
// the request went out with no user turn. The provider answers that with
// "messages must not be empty (2013)", the run fails, and the next message trims
// the same way, which is how one refusal became a session that could not recover.
// The provider counted the last request at 120k while the local estimate, which
// charges every stored reasoning block, read 400k. The unscaled cut saw the
// newest exchange at 150k and could not fit it, so it kept only the question.
// Scaled, the newest exchange is 45k and the history behind it is what goes.
func TestTrimCutsAtTheProvidersScale(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "old question"},
		{Role: llm.RoleAssistant, Content: "old answer", Reasoning: strings.Repeat("o", 1_000_000)},
		{Role: llm.RoleUser, Content: "new question"},
		{Role: llm.RoleAssistant, Content: "new answer", Reasoning: strings.Repeat("n", 600_000), Usage: llm.UsageInfo{InputTokens: 120000}},
	}}
	req := New(sess, "system").BuildWithLimit(100000)
	// The first user turn survives with the system prompt: it is the task
	// itself, above the cut.
	if len(req.Messages) != 4 {
		t.Fatalf("trimmed to %d messages, want the system prompt, the task, and the newest exchange", len(req.Messages))
	}
	if req.Messages[1].Text != "old question" {
		t.Fatalf("the task was dropped: %+v", req.Messages[1])
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleAssistant || last.Text != "new answer" {
		t.Fatalf("the newest exchange did not survive: %+v", last)
	}
}

func TestTrimScaleNeverExceedsOne(t *testing.T) {
	if got := trimScale(204000, 1100000); got < 0.18 || got > 0.19 {
		t.Fatalf("scale = %v, want about 0.185", got)
	}
	for _, tc := range [][2]int{{0, 100}, {100, 0}, {900, 400}} {
		if got := trimScale(tc[0], tc[1]); got != 1 {
			t.Fatalf("trimScale(%d, %d) = %v, want 1", tc[0], tc[1], got)
		}
	}
}

func TestOversizedTurnKeepsTheNewestQuestion(t *testing.T) {
	turn := func(question string) []sessionstore.Message {
		return []sessionstore.Message{
			{Role: llm.RoleUser, Content: "first question"},
			{Role: llm.RoleAssistant, Content: "first answer", Usage: llm.UsageInfo{InputTokens: 60000}},
			{Role: llm.RoleUser, Content: question},
			{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{ID: "new_call", Name: "read", Args: `{"path":"new"}`}}},
			{Role: llm.RoleTool, ToolCallID: "new_call", ToolResult: strings.Repeat("x", 20000)},
		}
	}
	for _, question := range []string{"second question", strings.Repeat("q ", 5000)} {
		req := New(&sessionstore.Session{Messages: turn(question)}, "system").BuildWithLimit(500)
		if len(req.Messages) < 2 {
			t.Fatalf("question of %d chars: %d messages, want the system prompt and a turn", len(question), len(req.Messages))
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != llm.RoleUser || strings.TrimSpace(last.Text) == "" {
			t.Fatalf("question of %d chars: last item = %+v, want a user turn", len(question), last)
		}
		for _, item := range req.Messages {
			if item.Kind == "tool_call" || item.Role == llm.RoleTool {
				t.Fatalf("question of %d chars: a tool item survived without its pair: %+v", len(question), item)
			}
		}
		if size := EstimateMessages(req.Messages); size > 500 {
			t.Fatalf("question of %d chars: request is %d tokens, over the 500 limit", len(question), size)
		}
	}
}

func TestTruncatePreservesHeadAndTail(t *testing.T) {
	long := strings.Repeat("A", 200)
	result := Truncate(long, 30)
	// Truncate adds a marker in the middle, so result can exceed 30 chars
	if len(result) > 50 {
		t.Fatalf("expected truncated output around 30 chars, got %d", len(result))
	}
	if !strings.Contains(result, "truncated") {
		t.Fatal("expected truncation marker")
	}
}

func TestEstimateTokens(t *testing.T) {
	// 4 chars per token
	if EstimateTokens("hello world") != 2 {
		t.Fatalf("expected 2 tokens for 11 chars, got %d", EstimateTokens("hello world"))
	}
}

func TestFormatMessagesIntoPrompt(t *testing.T) {
	items := []llm.Item{
		{Kind: "text", Role: llm.RoleSystem, Text: "sys"},
		{Kind: "text", Role: llm.RoleUser, Text: "hello"},
	}
	result := FormatMessagesIntoPrompt(items)
	if !strings.Contains(result, "SYSTEM:") {
		t.Fatal("expected SYSTEM in output")
	}
	if !strings.Contains(result, "USER:") {
		t.Fatal("expected USER in output")
	}
}

// A result behind the immediate exchange travels as a pointer: its head, so
// the shape of it survives, plus the marker naming where the full text lives.
// The immediate exchange itself renders whole.
func TestStaleToolResultsRenderAsPointers(t *testing.T) {
	spooled := "Large tool output saved to /sessions/tool-output/run_op.txt (48210 bytes). It is greppable from bash.\nShape: 47.1 kB, 900 lines\nHead:\n" + strings.Repeat("old line\n", 200)
	sess := &sessionstore.Session{
		ID: "test",
		Messages: []sessionstore.Message{
			{Role: llm.RoleUser, Content: "read the log"},
			{Role: llm.RoleAssistant, Content: "reading", ToolCalls: []sessionstore.ToolCallRef{{ID: "c1", Name: "read", Args: `{}`}}},
			{Role: llm.RoleTool, ToolCallID: "c1", ToolName: "read", ToolResult: spooled, ToolResultPresent: true},
			// The fold that ends the epoch. Everything behind this point has
			// folded into memory, so its bodies are worth shipping as pointers;
			// everything after it has not, and travels whole.
			{Role: llm.RoleSystem, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: "the log was read"}},
			{Role: llm.RoleUser, Content: "and now this"},
			{Role: llm.RoleAssistant, Content: "on it", ToolCalls: []sessionstore.ToolCallRef{{ID: "c2", Name: "bash", Args: `{}`}}},
			{Role: llm.RoleTool, ToolCallID: "c2", ToolName: "bash", ToolResult: "fresh output", ToolResultPresent: true},
		},
	}
	stored := sess.Messages[2].ToolResult
	req := New(sess, "system prompt").Build()
	var stale, fresh string
	for _, item := range req.Messages {
		if item.Role != llm.RoleTool {
			continue
		}
		if strings.Contains(item.Output, "fresh output") {
			fresh = item.Output
		} else {
			stale = item.Output
		}
	}
	if fresh != "fresh output" {
		t.Errorf("the immediate result was not rendered whole: %q", fresh)
	}
	if !strings.Contains(stale, "/sessions/tool-output/run_op.txt") {
		t.Errorf("the stale pointer lost the spool path: %.160q", stale)
	}
	if got := strings.Count(stale, "old line"); got >= 200 {
		t.Errorf("the stale body travelled whole: all 200 lines present")
	}
	if len(stale) >= len(spooled) {
		t.Errorf("nothing was saved: %d chars in, %d out", len(spooled), len(stale))
	}
	if !strings.Contains(stale, "older output") {
		t.Errorf("the stale pointer names no recovery: %.160q", stale)
	}
	if sess.Messages[2].ToolResult != stored {
		t.Error("rendering mutated the stored message")
	}
}

// Small stale results travel whole: pointerizing them would cost a marker to
// save nothing.
func TestSmallStaleResultsTravelWhole(t *testing.T) {
	sess := &sessionstore.Session{
		ID: "test",
		Messages: []sessionstore.Message{
			{Role: llm.RoleUser, Content: "first"},
			{Role: llm.RoleAssistant, Content: "ok"},
			{Role: llm.RoleTool, ToolCallID: "c1", ToolName: "read", ToolResult: "tiny", ToolResultPresent: true},
			{Role: llm.RoleUser, Content: "second"},
		},
	}
	req := New(sess, "system prompt").Build()
	for _, item := range req.Messages {
		if item.Role == llm.RoleTool && item.Output != "tiny" {
			t.Errorf("a small stale result was rewritten: %q", item.Output)
		}
	}
}

func TestPointerizeEpochBoundaryIsZeroWithoutCheckpoint(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "hello"},
		{Role: llm.RoleAssistant, Content: "hi"},
		{Role: llm.RoleTool, ToolResult: strings.Repeat("x", staleResultChars*2)},
	}
	if got := pointerizeEpochBoundary(messages); got != 0 {
		t.Fatalf("boundary = %d on a session with no checkpoint, want 0", got)
	}
	if out := pointerizeStaleResults(messages); out[2].ToolResult != messages[2].ToolResult {
		t.Fatal("a result ahead of an absent checkpoint was rewritten")
	}
}

func TestPointerizeEpochBoundarySitsAfterNewestCheckpoint(t *testing.T) {
	behind := strings.Repeat("y", staleResultChars*2)
	inside := strings.Repeat("z", staleResultChars*2)
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "old"},
		{Role: llm.RoleTool, ToolResult: behind},
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: "s1"}},
		{Role: llm.RoleUser, Content: "recent"},
		{Role: llm.RoleTool, ToolResult: inside},
	}
	if got := pointerizeEpochBoundary(messages); got != 3 {
		t.Fatalf("boundary = %d, want 3 (one past the checkpoint)", got)
	}
	out := pointerizeStaleResults(messages)
	if len(out) != len(messages) {
		t.Fatalf("length changed: %d", len(out))
	}
	if out[1].ToolResult == behind {
		t.Fatal("a result behind the boundary was left whole")
	}
	if out[4].ToolResult != inside {
		t.Fatal("a result inside the epoch was rewritten")
	}
	if messages[1].ToolResult != behind || messages[4].ToolResult != inside {
		t.Fatal("the stored messages were mutated")
	}
}

func TestPointerizeIsStableAcrossTurns(t *testing.T) {
	// The boundary must not follow the conversation. Appending a turn has to
	// leave every already-sent byte alone, or the provider's prefix cache stops
	// matching from the flip point on every run start.
	body := strings.Repeat("z", staleResultChars*2)
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "old"},
		{Role: llm.RoleTool, ToolResult: body},
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: "s1"}},
	}
	first := pointerizeStaleResults(messages)
	appended := append(append([]sessionstore.Message(nil), messages...),
		sessionstore.Message{Role: llm.RoleUser, Content: "new turn"})
	second := pointerizeStaleResults(appended)
	if first[1].ToolResult == body {
		t.Fatal("the result behind the boundary was not pointerized")
	}
	if first[1].ToolResult != second[1].ToolResult {
		t.Fatal("an already-sent result flipped between turns")
	}
	if second[3].Content != "new turn" {
		t.Fatal("the appended turn did not survive")
	}
}

// The Codex transport never sends stored reasoning, so a budget measured with
// it counted is larger than the request. Measured on the live provider, that
// was a fifth of every request, which is a fifth of real history trimmed away.
func TestReasoningReplayedDecidesWhatTheBudgetIsMeasuredAgainst(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "do the thing"},
		{Role: llm.RoleAssistant, Content: "on it", Reasoning: strings.Repeat("thinking ", 400)},
	}}
	withIt := New(sess, "system").Build()
	withoutIt := New(sess, "system").ReasoningReplayed(false).Build()
	if withoutIt.Usage.TokensRemaining <= withIt.Usage.TokensRemaining {
		t.Fatalf("excluding unsent reasoning left %d tokens of room, replaying left %d; the first should be larger",
			withoutIt.Usage.TokensRemaining, withIt.Usage.TokensRemaining)
	}
	// Default is unchanged, so every existing caller keeps measuring the whole
	// conversation.
	if got := EstimateMessages(withIt.Messages); got <= EstimateMessagesWithoutReasoning(withIt.Messages) {
		t.Fatal("the default estimate is not the larger one")
	}
}

// Over budget with reasoning counted, inside it without: the trim that follows
// is the behaviour that changes.
func TestReasoningReplayedStopsAnUnnecessaryTrim(t *testing.T) {
	// A limit the conversation fits under only if the reasoning that never goes
	// on the wire is not charged to it.
	const limit = 90
	build := func(replayed bool) []llm.Item {
		sess := &sessionstore.Session{Messages: []sessionstore.Message{
			{Role: llm.RoleUser, Content: "first question"},
			{Role: llm.RoleAssistant, Content: "first answer", Reasoning: strings.Repeat("r", 4000)},
			{Role: llm.RoleUser, Content: "second question"},
			{Role: llm.RoleAssistant, Content: "second answer"},
		}}
		return New(sess, "system").ReasoningReplayed(replayed).BuildWithLimit(limit).Messages
	}
	if len(build(true)) >= len(build(false)) {
		t.Fatalf("trimmed %d messages counting reasoning, %d excluding it",
			len(build(true)), len(build(false)))
	}
}

// The trim decision reads the provider's own count, not the local estimate.
// Stored reasoning is the bulk of the estimate and none of it is counted by the
// provider, so measuring locally fired the trim at a third of the real window
// and, once a group crossed the local figure, dropped everything but the
// system prompt.
func TestTrimReadsTheProviderCountNotTheEstimate(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "first question"},
		{Role: llm.RoleAssistant, Content: "first answer", Reasoning: strings.Repeat("r", 160000)},
		{Role: llm.RoleUser, Content: "second question"},
		// 20k counted by the provider for the request that produced this answer;
		// the local estimate of the same history is past 40k.
		{Role: llm.RoleAssistant, Content: "second answer", Usage: llm.UsageInfo{InputTokens: 20000}},
	}}
	req := New(sess, "system").BuildWithLimit(30000)
	if len(req.Messages) != 5 {
		t.Fatalf("the trim fired on the local estimate: %d messages left, want all 5", len(req.Messages))
	}
}

// And the other side: when the provider's count is past the limit the trim
// fires even though the local estimate would call the request small. The newest
// exchange survives; the history behind it is what goes. The first user turn
// survives too: it is the task itself, and the trim must not spend the goal
// to buy the noise.
func TestTrimFiresOnTheProviderCount(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "first question"},
		{Role: llm.RoleAssistant, Content: "first answer", Reasoning: strings.Repeat("r", 160000)},
		{Role: llm.RoleUser, Content: "second question"},
		{Role: llm.RoleAssistant, Content: "second answer", Usage: llm.UsageInfo{InputTokens: 60000}},
	}}
	req := New(sess, "system").BuildWithLimit(30000)
	if len(req.Messages) != 4 {
		t.Fatalf("expected system, the task, and the newest exchange, got %d messages", len(req.Messages))
	}
	if req.Messages[1].Role != llm.RoleUser || req.Messages[1].Text != "first question" {
		t.Fatalf("the task was dropped: %+v", req.Messages[1])
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleAssistant || last.Text != "second answer" {
		t.Fatalf("the newest exchange did not survive: %+v", last)
	}
}

func TestBuildSkipsNormalizationWhenStored(t *testing.T) {
	chunked := json.RawMessage(`[{"type":"reasoning.text","text":"abc","format":""},{"type":"reasoning.text","text":"def"}]`)
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, Content: "done.", Reasoning: "thinking", ReasoningDetails: chunked, ReasoningNormalized: true},
	}}
	messages := New(sess, "system").Build().Messages
	found := false
	for _, item := range messages {
		if item.Role == llm.RoleAssistant && item.Reason == "thinking" {
			found = true
			if string(item.ReasoningDetails) != string(chunked) {
				t.Fatalf("stored reasoning was re-normalized: %s", item.ReasoningDetails)
			}
		}
	}
	if !found {
		t.Fatalf("assistant message missing: %+v", messages)
	}
}

// Under budget pressure the trim used to make the checkpoint groups[0] and
// drop it first, emptying the compacted memory while the noisy recent turns
// kept. The checkpoint and the task itself now sit inside the protected
// prefix before any turn splitting.
func TestTrimKeepsTheCheckpointAndTheTask(t *testing.T) {
	filler := strings.Repeat("x", 6000)
	items := []llm.Item{
		{Kind: "text", Role: llm.RoleSystem, Text: "sys"},
		{Kind: "text", Role: llm.RoleUser, Text: "write the parser"},
		{Kind: "text", Role: llm.RoleAssistant, Text: "on it"},
		{Kind: "text", Role: llm.RoleUser, Text: "<conversation-checkpoint>\n<memory>fold summary</memory>\n</conversation-checkpoint>"},
		{Kind: "text", Role: llm.RoleUser, Text: filler},
		{Kind: "text", Role: llm.RoleAssistant, Text: filler},
		{Kind: "text", Role: llm.RoleUser, Text: "last question"},
	}
	// Only the newest group fits; everything before it in the tail is
	// dropped, and the memory must not go with it.
	got := trimCompleteTurns(items, 2100, false, 1)
	joined := ""
	for _, item := range got {
		joined += item.Text + "\n"
	}
	if !strings.Contains(joined, "fold summary") {
		t.Fatalf("the checkpoint was dropped: %d items, %q", len(got), joined[:200])
	}
	if !strings.Contains(joined, "write the parser") {
		t.Fatalf("the task was dropped: %q", joined[:200])
	}
	if strings.Contains(joined, filler[:100]) {
		t.Fatalf("the trim did not trim: %d items", len(got))
	}
}

// No checkpoint in the session: the first real user turn still sits above
// the cut, so pressure spends the middle of the conversation, not the task.
func TestTrimKeepsTheFirstUserTurnWithoutACheckpoint(t *testing.T) {
	filler := strings.Repeat("y", 6000)
	items := []llm.Item{
		{Kind: "text", Role: llm.RoleSystem, Text: "sys"},
		{Kind: "text", Role: llm.RoleUser, Text: "build the thing"},
		{Kind: "text", Role: llm.RoleAssistant, Text: filler},
		{Kind: "text", Role: llm.RoleUser, Text: filler},
		{Kind: "text", Role: llm.RoleAssistant, Text: filler},
		{Kind: "text", Role: llm.RoleUser, Text: "final ask"},
	}
	got := trimCompleteTurns(items, 2100, false, 1)
	joined := ""
	for _, item := range got {
		joined += item.Text + "\n"
	}
	if !strings.Contains(joined, "build the thing") || !strings.Contains(joined, "final ask") {
		t.Fatalf("the task or the ask was dropped: %d items", len(got))
	}
}

// newestQuestionOnly picks "the last user text" when one trailing turn is
// too large to send whole. Persisted system notes and the goal nudge are
// also RoleUser text, and picking one of those collapses the request to a
// message the user never wrote.
func TestNewestQuestionOnlySkipsSyntheticTurns(t *testing.T) {
	measure := func(list []llm.Item) int { return len(list) / 4 }
	prefix := []llm.Item{{Kind: "text", Role: llm.RoleSystem, Text: "sys"}}
	groups := [][]llm.Item{{
		{Kind: "text", Role: llm.RoleUser, Text: "why is the build red?"},
		{Kind: "text", Role: llm.RoleAssistant, Text: "looking"},
		{Kind: "text", Role: llm.RoleUser, Text: "[system note] the goal is still open"},
	}}
	got := newestQuestionOnly(prefix, groups, 4000, false, measure)
	// The prefix plus the real question survive; the note does not.
	if len(got) != 2 || got[1].Text != "why is the build red?" {
		t.Fatalf("kept the synthetic note: %#v", got)
	}
	// Checkpoint renders and the goal nudge are skipped the same way.
	nudged := [][]llm.Item{{
		{Kind: "text", Role: llm.RoleUser, Text: "real ask here"},
		{Kind: "text", Role: llm.RoleUser, Text: "Continue working autonomously on the active goal. Make progress"},
	}}
	got = newestQuestionOnly(prefix, nudged, 4000, false, measure)
	if len(got) != 2 || got[1].Text != "real ask here" {
		t.Fatalf("kept the nudge: %#v", got)
	}
}

// requestSize reads the last assistant's reported context size. After a
// fold, that number describes the pre-fold request the checkpoint no
// longer carries, and chasing it trims a request that already fits.
func TestRequestSizeIgnoresUsageBehindTheCheckpoint(t *testing.T) {
	sess := &sessionstore.Session{Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, Usage: llm.UsageInfo{InputTokens: 90000, OutputTokens: 10}},
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: "folded"}},
	}}
	rendered := []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "hello"}}
	size := requestSize(sess, rendered, false)
	if size >= 90000 {
		t.Fatalf("stale pre-fold usage survived the fold: %d", size)
	}
	// A turn that ran after the checkpoint speaks for the projection.
	sess.Messages = append(sess.Messages, sessionstore.Message{
		Role: llm.RoleAssistant, Usage: llm.UsageInfo{InputTokens: 2000, OutputTokens: 10},
	})
	size = requestSize(sess, rendered, false)
	if size < 2000 {
		t.Fatalf("post-checkpoint usage ignored: %d", size)
	}
}
