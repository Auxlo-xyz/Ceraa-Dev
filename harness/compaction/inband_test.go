package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// validTestMemory carries every required heading. Built from the template's
// own list rather than restated, so it tracks new sections on its own.
func validTestMemory() string {
	var b strings.Builder
	for _, heading := range requiredMemoryHeadings() {
		fmt.Fprintf(&b, "## %s\nA body line for %s.\n", heading, heading)
	}
	return b.String()
}

func TestTemplateRequiresTheWorkStateSections(t *testing.T) {
	required := requiredMemoryHeadings()
	want := []string{"Immediate State", "Objective", "Progress", "Workstreams", "In-flight & Blocked", "Errors & Fixes", "Tool Outcomes", "Verification State", "User's consistent remarks", "Relevant Files", "Decisions", "Superseded State", "Open Decisions", "Do Not Do", "Next Steps", "Handoff", "Design Lessons Learnt", "Findings", "Key References", "Memory Harvest"}
	if len(required) != len(want) {
		t.Fatalf("template has %d headings, want %d: %v", len(required), len(want), required)
	}
	for i, heading := range want {
		if required[i] != heading {
			t.Errorf("heading %d = %q, want %q", i, required[i], heading)
		}
	}
}

func TestValidateMemoryAcceptsACompleteMemory(t *testing.T) {
	if err := validateMemory(validTestMemory(), ""); err != nil {
		t.Errorf("a complete memory was rejected: %v", err)
	}
}

func TestValidateMemoryRejectsABrokenOne(t *testing.T) {
	headings := requiredMemoryHeadings()
	for _, tc := range []struct {
		name string
		make func() string
	}{
		{"missing section", func() string {
			var b strings.Builder
			for _, h := range headings[1:] {
				fmt.Fprintf(&b, "## %s\nBody.\n", h)
			}
			return b.String()
		}},
		{"out of order", func() string {
			var b strings.Builder
			for i := len(headings) - 1; i >= 0; i-- {
				fmt.Fprintf(&b, "## %s\nBody.\n", headings[i])
			}
			return b.String()
		}},
		{"empty section", func() string {
			var b strings.Builder
			for i, h := range headings {
				fmt.Fprintf(&b, "## %s\n", h)
				if i != 2 {
					b.WriteString("Body.\n")
				}
			}
			return b.String()
		}},
		{"one-line stub", func() string { return "Looks good, moving on." }},
		{"nothing", func() string { return "   " }},
	} {
		if err := validateMemory(tc.make(), ""); err == nil {
			t.Errorf("%s: a broken memory passed validation", tc.name)
		}
	}
}

// memoryServer serves SSE content replies and records every request body. A
// reply starting with "TOOL:" is sent as a tool call instead of text.
type memoryServer struct {
	t       *testing.T
	replies []string
	bodies  []map[string]any
	server  *httptest.Server
}

func newMemoryServer(t *testing.T, replies ...string) *memoryServer {
	s := &memoryServer{t: t, replies: append([]string{}, replies...)}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		s.bodies = append(s.bodies, decoded)
		reply := ""
		if len(s.replies) > 0 {
			reply, s.replies = s.replies[0], s.replies[1:]
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.HasPrefix(reply, "TOOL:") {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"%s\",\"arguments\":\"{}\"}}]}}]}\n\n",
				reply[len("TOOL:"):])
		} else {
			encoded, _ := json.Marshal(reply)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", encoded)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	return s
}

func (s *memoryServer) close() { s.server.Close() }

func (s *memoryServer) lastBody(t *testing.T) map[string]any {
	t.Helper()
	if len(s.bodies) == 0 {
		t.Fatal("no request reached the server")
	}
	return s.bodies[len(s.bodies)-1]
}

func inBandCompactor(server *httptest.Server, live []llm.Item) *Compactor {
	c := &Compactor{
		LLM:          llm.ProviderConfig{BaseURL: server.URL, APIKey: "k", Model: "m"},
		Settings:     DefaultSettings(),
		ContextLimit: 32000,
	}
	c.Settings.Keep.Tokens = 100
	c.LiveRequest = func(context.Context, *sessionstore.Session) llm.StreamRequest {
		return llm.StreamRequest{
			Messages: live,
			Tools:    []llm.ToolDef{{Name: "read", Description: "read a file", Parameters: map[string]any{"type": "object"}}},
		}
	}
	return c
}

func compactionTestSession() *sessionstore.Session {
	return &sessionstore.Session{
		ID: "tg-test",
		Messages: []sessionstore.Message{
			{Role: llm.RoleUser, Content: "fix the index"},
			{Role: llm.RoleAssistant, Content: "on it", ToolCalls: []sessionstore.ToolCallRef{{ID: "c1", Name: "read", Args: `{"path":"/repo/types.ts"}`}}},
			{Role: llm.RoleTool, ToolCallID: "c1", ToolName: "read", ToolResult: strings.Repeat("a matching line\n", 60)},
			{Role: llm.RoleUser, Content: "and now write the tests"},
			{Role: llm.RoleAssistant, Content: "tests written, moving on"},
		},
	}
}

func TestInBandCompactionWritesMemoryOverTheLiveRequest(t *testing.T) {
	srv := newMemoryServer(t, validTestMemory())
	defer srv.close()
	sess := compactionTestSession()
	live := []llm.Item{
		{Kind: "text", Role: llm.RoleUser, Text: "fix the index"},
		{Kind: "text", Role: llm.RoleAssistant, Text: "on it"},
	}
	c := inBandCompactor(srv.server, live)
	ok, err := c.Compact(context.Background(), sess)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if !ok {
		t.Fatal("nothing was compacted")
	}
	body := srv.lastBody(t)
	if _, hasTools := body["tools"]; !hasTools {
		t.Error("the memory request carries no tools, so its cache prefix is cold")
	}
	if body["tool_choice"] != "none" {
		t.Errorf("tool_choice = %v, want none", body["tool_choice"])
	}
	messages, _ := body["messages"].([]any)
	if len(messages) == 0 {
		t.Fatal("the request carries no messages")
	}
	last, _ := messages[len(messages)-1].(map[string]any)
	content, _ := last["content"].(string)
	for _, section := range []string{"## In-flight & Blocked", "## Errors & Fixes", "## Handoff"} {
		if !strings.Contains(content, section) {
			t.Errorf("the appended instruction does not carry %q: %.120q", section, content)
		}
	}
	found := false
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			found = true
			if err := validateMemory(message.Compaction.Memory, ""); err != nil {
				t.Errorf("the stored checkpoint fails validation: %v", err)
			}
		}
	}
	if !found {
		t.Error("no checkpoint was written to the session")
	}
	for _, message := range sess.Messages {
		if strings.Contains(message.Content, "Record what you need to remember from everything above") {
			t.Error("the instruction leaked into the session transcript")
		}
	}
}

// A memory writer must not recite a session that never existed. The stored prefix
// through the fold boundary is exactly what the last accepted request rendered,
// so replaying it shares the live request's positions and rides the provider's
// cache; a stitched retrospective clone re-reads the same body at full price.
func TestInBandMemoryWriterReplaysTheStoredPrefix(t *testing.T) {
	srv := newMemoryServer(t, validTestMemory())
	defer srv.close()
	sess := &sessionstore.Session{
		ID: "tg-test",
		Messages: []sessionstore.Message{
			{Role: llm.RoleSystem, Content: "you are the agent", Usage: llm.UsageInfo{InputTokens: 100}},
			{Role: llm.RoleUser, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: "prior facts from the last fold", Seq: 4}, Usage: llm.UsageInfo{InputTokens: 50}},
			{Role: llm.RoleUser, Content: "fix the index", Usage: llm.UsageInfo{InputTokens: 30}},
			{Role: llm.RoleAssistant, Content: "on it", ToolCalls: []sessionstore.ToolCallRef{{ID: "c1", Name: "read", Args: `{"path":"/repo/types.ts"}`}}, Usage: llm.UsageInfo{InputTokens: 30}},
			{Role: llm.RoleTool, ToolCallID: "c1", ToolName: "read", ToolResult: strings.Repeat("a matching line\n", 200), Usage: llm.UsageInfo{InputTokens: 300}},
			{Role: llm.RoleUser, Content: "keep going", Usage: llm.UsageInfo{InputTokens: 30}},
			{Role: llm.RoleAssistant, Content: "halfway there", Usage: llm.UsageInfo{InputTokens: 10000}},
			{Role: llm.RoleUser, Content: "and now the final exchange", Usage: llm.UsageInfo{InputTokens: 30}},
			{Role: llm.RoleAssistant, Content: "the final exchange is done", Usage: llm.UsageInfo{InputTokens: 10000}},
		},
	}
	original := make([]sessionstore.Message, len(sess.Messages))
	copy(original, sess.Messages)
	live := []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "fix the index"}}
	c := inBandCompactor(srv.server, live)
	var captured *sessionstore.Session
	base := c.LiveRequest
	c.LiveRequest = func(ctx context.Context, s *sessionstore.Session) llm.StreamRequest {
		if captured == nil {
			captured = &sessionstore.Session{ID: s.ID, Messages: append([]sessionstore.Message(nil), s.Messages...)}
		}
		return base(ctx, s)
	}
	ok, err := c.Compact(context.Background(), sess)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if !ok {
		t.Fatal("nothing was compacted")
	}
	if captured == nil {
		t.Fatal("no memory request reached LiveRequest")
	}
	// The memory session must be a contiguous prefix of the STORED session:
	// same room in the same order, checkpoints verbatim, no synthetic stitch in
	// front, and no slice of the retained tail behind it.
	if len(captured.Messages) >= len(original) {
		t.Fatalf("memory session carries %d messages, want fewer than the retained tail allows (%d)", len(captured.Messages), len(original))
	}
	for i, message := range captured.Messages {
		if message.Content != original[i].Content || message.ToolResult != original[i].ToolResult || message.Role != original[i].Role || message.ToolCallID != original[i].ToolCallID {
			t.Fatalf("memory position %d is not the stored prefix: got %s %q, want %s %q", i, message.Role, message.Content, original[i].Role, original[i].Content)
		}
		if message.Usage != original[i].Usage {
			t.Errorf("memory copy at %d kept Usage %+v, want the provider-reported Usage %+v kept so the fit check reads the reported size", i, message.Usage, original[i].Usage)
		}
	}
	foundCheckpoint := false
	for _, message := range captured.Messages {
		if message.Compaction != nil && message.Compaction.Memory == "prior facts from the last fold" {
			foundCheckpoint = true
		}
	}
	if !foundCheckpoint {
		t.Error("the standing checkpoint did not ride along in the memory prefix, so its unresolved items are dropped")
	}
	// The fold consolidates the prior summary into the new checkpoint: the
	// system head survives, the old checkpoint does not stack beside the new
	// one, and exactly one checkpoint stands.
	if sess.Messages[0].Content != original[0].Content {
		t.Error("the rewrite disturbed the system head")
	}
	standing := 0
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			standing++
			if message.Compaction.Memory == "prior facts from the last fold" {
				t.Error("the prior checkpoint survived beside the new one")
			}
		}
	}
	if standing != 1 {
		t.Errorf("standing checkpoints = %d, want 1", standing)
	}
}

func TestInvalidMemoriesAreRefusedWithNothingWritten(t *testing.T) {
	srv := newMemoryServer(t, "Looks good, moving on.", "Still not a memory.")
	defer srv.close()
	sess := compactionTestSession()
	c := inBandCompactor(srv.server, []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "fix the index"}})
	if _, err := c.Compact(context.Background(), sess); err == nil {
		t.Fatal("two invalid memories were accepted as a checkpoint")
	}
	if len(srv.bodies) != memoryAttempts {
		t.Fatalf("want exactly %d attempts, got %d requests", memoryAttempts, len(srv.bodies))
	}
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			t.Fatal("a failing memory was still written as the checkpoint")
		}
	}
}

func TestInBandCompactionRetriesAToolCallAndKeepsGoing(t *testing.T) {
	srv := newMemoryServer(t, "TOOL:read", validTestMemory())
	defer srv.close()
	sess := compactionTestSession()
	c := inBandCompactor(srv.server, []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "fix the index"}})
	ok, err := c.Compact(context.Background(), sess)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if !ok {
		t.Fatal("nothing was compacted")
	}
	if len(srv.bodies) != 2 {
		t.Fatalf("want a failed attempt and a retry, got %d requests", len(srv.bodies))
	}
	for _, message := range sess.Messages {
		if message.Compaction != nil && message.Compaction.Memory != validTestMemory() {
			t.Errorf("the checkpoint is not the retried memory: %.80q", message.Compaction.Memory)
		}
	}
}

func TestInBandCompactionIsRefusedWhenTheContextCannotCarryIt(t *testing.T) {
	srv := newMemoryServer(t, validTestMemory())
	defer srv.close()
	// The provider's own last report for this prefix leaves no room for the
	// memory's output budget beside it, so the compaction fails honestly
	// instead of faking a checkpoint from a conversation that cannot be sent.
	sess := compactionTestSession()
	sess.Messages[1].Usage = llm.UsageInfo{InputTokens: 39000}
	sess.Messages[2].ToolResult = "ok"
	live := []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "fix the index"}}
	c := inBandCompactor(srv.server, live)
	c.ContextLimit = 7000
	if _, err := c.Compact(context.Background(), sess); err == nil {
		t.Fatal("an impossible compaction succeeded")
	}
	if len(srv.bodies) != 0 {
		t.Fatalf("a request went out that could not fit the window: %d requests", len(srv.bodies))
	}
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			t.Fatal("a checkpoint was written without a memory behind it")
		}
	}
}

func TestCompactionWithoutALiveRequestIsAnError(t *testing.T) {
	srv := newMemoryServer(t, validTestMemory())
	defer srv.close()
	sess := compactionTestSession()
	c := &Compactor{
		LLM:          llm.ProviderConfig{BaseURL: srv.server.URL, APIKey: "k", Model: "m"},
		Settings:     DefaultSettings(),
		ContextLimit: 32000,
	}
	c.Settings.Keep.Tokens = 100
	if _, err := c.Compact(context.Background(), sess); err == nil {
		t.Fatal("a compaction with no request to writeMemory over succeeded")
	}
	if len(srv.bodies) != 0 {
		t.Fatal("a request went out with no live request behind it")
	}
	for _, message := range sess.Messages {
		if message.Compaction != nil {
			t.Fatal("a checkpoint was written without a memory behind it")
		}
	}
}

// A giant turn near the tail folds by steps: the tiny budget keeps the
// newest whole steps that fit, including the giant turn's own call step,
// while the giant user message itself folds. No exchange is protected
// whole any more.
func TestRecentKeepsNewestWholeStepsWithinBudget(t *testing.T) {
	messages := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "first task"},
		{Role: llm.RoleAssistant, Content: "done", ToolCalls: []sessionstore.ToolCallRef{{ID: "c0", Name: "read", Args: `{}`}}},
		{Role: llm.RoleTool, ToolCallID: "c0", ToolName: "read", ToolResult: "ok"},
		{Role: llm.RoleUser, Content: "the giant turn " + strings.Repeat("x", 40000)},
		{Role: llm.RoleAssistant, Content: "handled", ToolCalls: []sessionstore.ToolCallRef{{ID: "c1", Name: "bash", Args: `{}`}}},
		{Role: llm.RoleTool, ToolCallID: "c1", ToolName: "bash", ToolResult: "done"},
		{Role: llm.RoleUser, Content: "Continue"},
		{Role: llm.RoleUser, Content: "Gg"},
	}
	head, recent := selectMessageUnits(messages, 0.001)
	if len(recent) != 4 || recent[2].Content != "Continue" || recent[3].Content != "Gg" {
		t.Fatalf("recent is not the newest whole steps: %+v", recent)
	}
	if len(head) != 4 {
		t.Fatalf("head holds %d messages, want first exchange plus the giant opener", len(head))
	}
}
