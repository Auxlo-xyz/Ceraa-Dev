package compaction

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"

	"ceraa/internal/sessiondb"
)

var memoryIDCounter atomic.Int64

func uniqueMemoryID() string {
	return fmt.Sprintf("tg-memory-%d", memoryIDCounter.Add(1))
}

func memoryCompactor(t *testing.T) (*Compactor, string, string) {
	t.Helper()
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	return c, dir, uniqueMemoryID()
}

var (
	fazeStoreOnce sync.Once
	fazeStoreDir  string
)

// useFazeDocs points the document store at one shared temporary faze database
// for the duration of a test, then restores the package-wide docs-off state.
// The database stays open for the whole test binary once opened, so every
// test shares one directory and keys its data under a unique session id.
func useFazeDocs(t *testing.T) {
	t.Helper()
	fazeStoreOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ceraa-faze-memory-test")
		if err != nil {
			t.Fatal(err)
		}
		fazeStoreDir = dir
	})
	t.Setenv("CERAA_FAZE_DIR", fazeStoreDir)
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)
}

func headMessages() []sessionstore.Message {
	return []sessionstore.Message{
		{Role: "user", Content: "fix the index"},
		{Role: "assistant", ToolCalls: []sessionstore.ToolCallRef{
			{ID: "1", Name: "read", Args: `{"path":"/repo/types.ts"}`},
		}},
		{Role: "tool", ToolName: "read", ToolResult: "token is sk-live-ARCHIVESECRET123456"},
		{Role: "assistant", ToolCalls: []sessionstore.ToolCallRef{
			{ID: "2", Name: "write", Args: `{"path":"/repo/types.ts","content":"secret-value-here"}`},
		}},
	}
}

func TestMemoryKeepsTheDiscardedHead(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	c.storeMemory(id, MemoryEntry{Seq: 125, Memory: "## Objective\nfix the index", Discarded: headMessages()})

	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatalf("the memory did not read back: %v", err)
	}
	if !exists {
		t.Fatal("no memory written")
	}
	if len(got.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(got.Entries))
	}
	entry := got.Entries[0]
	if entry.Seq != 125 {
		t.Errorf("seq = %d, want 125", entry.Seq)
	}
	if !strings.Contains(entry.Memory, "fix the index") {
		t.Errorf("the memory is not stored alongside the head: %q", entry.Memory)
	}
	// The whole point: the discarded messages survive, structured, so the memory
	// can be checked against them later.
	if len(entry.Discarded) != 4 {
		t.Fatalf("discarded = %d messages, want 4", len(entry.Discarded))
	}
	var found bool
	for _, message := range entry.Discarded {
		for _, call := range message.ToolCalls {
			if call.Name == "write" && strings.Contains(call.Args, "types.ts") {
				found = true
			}
		}
	}
	if !found {
		t.Error("the write call and its path are not in the memory; an audit needs the tool, the path and the order")
	}
}

func TestMemoryRedactsStoredSecretValues(t *testing.T) {
	redact.ResetLiterals()
	redact.RegisterLiteral("sk-live-ARCHIVESECRET123456")
	t.Cleanup(redact.ResetLiterals)

	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	c.storeMemory(id, MemoryEntry{Seq: 1, Memory: "memory", Discarded: headMessages()})

	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(got.Entries) != 1 {
		t.Fatalf("the stored entry is missing: exists=%v entries=%d", exists, len(got.Entries))
	}
	var blob strings.Builder
	entry := got.Entries[0]
	blob.WriteString(entry.Memory)
	for _, message := range entry.Discarded {
		blob.WriteString(message.Content)
		for _, call := range message.ToolCalls {
			blob.WriteString(call.Args)
		}
		blob.WriteString(message.ToolResult)
	}
	raw := blob.String()
	if strings.Contains(raw, "sk-live-ARCHIVESECRET123456") {
		t.Error("the memory holds a stored credential value in plaintext")
	}
	// Redaction must not destroy what an audit needs.
	if !strings.Contains(string(raw), "types.ts") {
		t.Error("redaction removed the paths, which is the part an audit actually reads")
	}
	// The value must still be visibly present, masked: an audit needs to see that a
	// credential was in play, not to read it.
	if !strings.Contains(string(raw), "token is") {
		t.Error("redaction removed the surrounding text, so the audit cannot see that a credential was involved")
	}
}

// Every entry is kept. This used to retain only the newest MemoryKeep, which
// meant the third fold in a session silently destroyed the first fold's only
// copy of the messages it had discarded - the copy exists nowhere else, because
// the live transcript no longer holds them either.
func TestMemoryRetainsEveryEntry(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	const folds = 7
	for seq := 1; seq <= folds; seq++ {
		c.storeMemory(id, MemoryEntry{Seq: seq, Memory: "memory", Discarded: headMessages()})
	}
	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("no memory written")
	}
	if len(got.Entries) != folds {
		t.Fatalf("entries = %d, want %d; an old fold's discarded messages were deleted", len(got.Entries), folds)
	}
	// Oldest first, so a reader can address an entry by a stable index.
	for i, entry := range got.Entries {
		if entry.Seq != i+1 {
			t.Fatalf("entry %d has seq %d; order changed and the recall tool addresses entries by index", i, entry.Seq)
		}
		if len(entry.Discarded) == 0 {
			t.Fatalf("entry %d kept its memory but lost the messages it discarded", i)
		}
	}
}

// A missing or corrupt sidecar must not stop a new one being written: the
// compaction has already succeeded by this point.
func TestMemorySurvivesACorruptSidecar(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	path := filepath.Join(dir, id+".compacted.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.storeMemory(id, MemoryEntry{Seq: 7, Memory: "memory", Discarded: headMessages()})
	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatalf("a corrupt sidecar stopped the write: %v", err)
	}
	if !exists || len(got.Entries) != 1 {
		t.Errorf("the memory did not come back whole: exists=%v entries=%d", exists, len(got.Entries))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("the corrupt sidecar survived the import; the store leaves no JSON behind")
	}
}

// Unset MemoryDir means no side effect at all, so a caller with nowhere to put it
// behaves exactly as before.
func TestMemoryIsOffWhenUnconfigured(t *testing.T) {
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens}
	if c.MemoryDir != "" {
		t.Fatal("archiving should be off by default")
	}
	c.storeMemory("id", MemoryEntry{Seq: 1, Memory: "memory", Discarded: headMessages()}) // must not panic or write
}

// The memory is a diagnostic, never an input. If anything read it back into a
// request, the thing it is meant to protect (the memory) would be changeable by
// a sidecar file. The only reader is the appender in memory.go, which carries
// old entries forward to disk; the instruction below is the only
// compaction-authored text that reaches a model.
func TestMemoryDoesNotReachThePrompt(t *testing.T) {
	instruction := compactionInstruction(1, nil, "")
	for _, leak := range []string{"discarded", ".compacted.json", "read_files"} {
		if strings.Contains(instruction, leak) {
			t.Errorf("the compaction instruction mentions %q; the memory must not be readable by the model", leak)
		}
	}
}

// A fold entry must carry what the turn cost. The memory says what happened;
// the stats say what the happening cost. Without them a compaction is only
// readable, not accountable - you cannot tell one that saved money from one
// that spent 200k tokens to save them, which is the comparison that decides
// whether the trigger threshold is set right.
func TestAFoldEntryCarriesTheTurnCost(t *testing.T) {
	c, dir, id := memoryCompactor(t)
	sess := &sessionstore.Session{ID: id, Runs: []sessionstore.Run{{
		ID: "run-9", Step: 3, Requests: 11,
		Usage: llm.UsageInfo{
			InputTokens: 900, OutputTokens: 120,
			CachedInputTokens: 80000, CacheWriteTokens: 4000,
		},
		Cost:         llm.CostInfo{TotalUSD: 1.25, Known: true},
		ProviderHost: "opencode.ai",
		PricingModel: "openai/gpt-5.6-luna",
	}}}

	stats := memoryStats(sess, 355)
	stats.MessagesAfter = 147
	useFazeDocs(t)
	c.storeMemory(id, MemoryEntry{
		Kind: MemoryFold, Seq: 355, Memory: "memory",
		Discarded: headMessages(), Stats: stats,
	})

	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(got.Entries) != 1 {
		t.Fatalf("the stored entry is missing: exists=%v entries=%d", exists, len(got.Entries))
	}
	e := got.Entries[0]
	if e.Kind != MemoryFold {
		t.Errorf("kind = %q, want %q", e.Kind, MemoryFold)
	}
	if e.Stats.RunID != "run-9" || e.Stats.Step != 3 || e.Stats.Requests != 11 {
		t.Errorf("run identity lost: %+v", e.Stats)
	}
	if e.Stats.CachedInputTokens != 80000 || e.Stats.CacheWriteTokens != 4000 {
		t.Errorf("cache counts lost: %+v", e.Stats)
	}
	if e.Stats.InputTokens != 900 || e.Stats.OutputTokens != 120 {
		t.Errorf("token counts lost: %+v", e.Stats)
	}
	if e.Stats.CostUSD != 1.25 || !e.Stats.CostKnown {
		t.Errorf("cost lost or untrusted-but-unmarked: %+v", e.Stats)
	}
	if e.Stats.MessagesBefore != 355 || e.Stats.MessagesAfter != 147 {
		t.Errorf("transcript sizes lost: %+v", e.Stats)
	}
	if e.Stats.ProviderHost != "opencode.ai" || e.Stats.Model != "openai/gpt-5.6-luna" {
		t.Errorf("route attribution lost: %+v", e.Stats)
	}
	// The messages themselves must survive alongside the numbers.
	if len(e.Discarded) != len(headMessages()) {
		t.Errorf("discarded messages = %d, want %d", len(e.Discarded), len(headMessages()))
	}
}

// A tier merge deletes no messages. What it deletes is the set of memories it
// folded into one, and that is the only thing the entry has to carry.
func TestAMergeEntryKeepsTheAbsorbedMemories(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	absorbed := []string{"## Objective\nship the parser", "## State\ntests green"}
	c.storeMemory(id, MemoryEntry{
		Kind: MemoryMerge, Seq: 10, Memory: "merged",
		Absorbed: absorbed, Stats: memoryStats(nil, 10),
	})

	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(got.Entries) != 1 {
		t.Fatalf("the stored entry is missing: exists=%v entries=%d", exists, len(got.Entries))
	}
	e := got.Entries[0]
	if e.Kind != MemoryMerge {
		t.Errorf("kind = %q, want %q", e.Kind, MemoryMerge)
	}
	if len(e.Absorbed) != 2 || e.Absorbed[0] != absorbed[0] || e.Absorbed[1] != absorbed[1] {
		t.Errorf("absorbed memories = %v, want %v", e.Absorbed, absorbed)
	}
	if len(e.Discarded) != 0 {
		t.Errorf("a merge discarded %d messages; a merge discards memories, not messages", len(e.Discarded))
	}
}

// An absent discarded set must stay absent rather than becoming an empty list,
// or every merge entry would claim to have discarded nothing that reads as
// something.
func TestAMergeEntryHasNoEmptyDiscardedList(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	c.storeMemory(id, MemoryEntry{Kind: MemoryMerge, Seq: 1, Memory: "merged", Absorbed: []string{"one"}})
	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(got.Entries) != 1 {
		t.Fatalf("the stored entry is missing: exists=%v entries=%d", exists, len(got.Entries))
	}
	if got.Entries[0].Discarded != nil {
		t.Error("a merge entry wrote an absent field as an empty list")
	}
}

// The memory has one home: the faze document store. No JSON sidecar is
// written beside the session, so there is no second copy to drift or leak.
func TestMemoryStoresInFazeNotJson(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	c.storeMemory(id, MemoryEntry{Seq: 1, Memory: "memory", Discarded: headMessages()})
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range entries {
		if strings.HasSuffix(item.Name(), ".compacted.json") {
			t.Errorf("the memory wrote a JSON sidecar after all: %s", item.Name())
		}
	}
	got, exists, err := ReadMemory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(got.Entries) != 1 {
		t.Fatalf("the memory is not readable back from faze: exists=%v entries=%d", exists, len(got.Entries))
	}
}

// The all-sessions recall reads the faze store, not just legacy sidecars.
func TestListMemoriesReadsFaze(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	older := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	c.storeMemory("tg-old", MemoryEntry{Seq: 1, Memory: "old", At: older, Discarded: headMessages()})
	c.storeMemory("tg-new", MemoryEntry{Seq: 2, Memory: "new", At: newer, Discarded: headMessages()})
	out, err := ListMemories(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tg-old") || !strings.Contains(out, "tg-new") {
		t.Fatalf("the listing is missing sessions: %q", out)
	}
	if strings.Index(out, "tg-new") > strings.Index(out, "tg-old") {
		t.Errorf("the newest session is not listed first: %q", out)
	}
}

// A session with no run has no run to attribute cost to. Recording zeros is the
// honest answer; borrowing the previous turn's numbers would be worse than none.
func TestMemoryStatsWithoutARunAreZeroNotGuessed(t *testing.T) {
	s := memoryStats(&sessionstore.Session{ID: "x"}, 42)
	if s.RunID != "" || s.InputTokens != 0 || s.CostKnown {
		t.Errorf("stats invented for a session with no runs: %+v", s)
	}
	if s.MessagesBefore != 42 {
		t.Errorf("the one thing known was lost: %+v", s)
	}
}

// An oversized discarded head is shrunk before it is dropped: tool results
// and reasoning are the bulk and go first, user text survives, and only a
// head too large even shrunk loses anything at all.
func TestWriteMemoryShrinksTheHeadBeforeDroppingIt(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	huge := strings.Repeat("tool output noise ", 2000) // ~36 KB
	directive := "always run the tests before reporting done"
	c.storeMemory("ses", MemoryEntry{Kind: MemoryFold, Seq: 1, Discarded: []sessionstore.Message{
		{Role: "user", Content: directive},
		{Role: "tool", ToolName: "read", ToolResult: huge},
		{Role: "assistant", Content: "thinking out loud", Reasoning: strings.Repeat("chain of thought ", 500)},
	}})
	memory, ok, err := ReadMemory(dir, "ses")
	if err != nil || !ok {
		t.Fatalf("memory missing: %v %v", ok, err)
	}
	entry := memory.Entries[0]
	if entry.Truncated {
		t.Fatal("a shrunken head was still dropped whole")
	}
	found := false
	for _, m := range entry.Discarded {
		if m.Role == "user" && strings.Contains(m.Content, directive) {
			found = true
		}
		if m.Reasoning != "" {
			t.Error("reasoning survived the shrink")
		}
		if len(m.ToolResult) > memoryToolKeep+64 {
			t.Errorf("tool result kept %d bytes, over the keep", len(m.ToolResult))
		}
	}
	if !found {
		t.Error("the user's directive did not survive the shrink")
	}
}

// December bug #3, part B (Trey, 2026-12-01): the stored copy of
// tool-call args keeps the NAME of a stored secret visible —
// run_command_with_secret's "secret"/"env_var" carry references the secret
// store resolves at run time, and memory retrieval needs to know which
// secret a call used. Real credential values still scrub, in place.
func TestMemoryKeepsSecretReferenceNames(t *testing.T) {
	msgs := []sessionstore.Message{{
		Role: llm.RoleAssistant,
		ToolCalls: []sessionstore.ToolCallRef{{
			ID:   "call-1",
			Name: "run_command_with_secret",
			Args: `{"command":"git push","secret":"GITLAB_TOKEN","env_var":"GITLAB_TOKEN"}`,
		}},
	}}
	out := redactMemoryMessages(msgs)
	got := out[0].ToolCalls[0].Args
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("stored args came back unparseable: %s", got)
	}
	if parsed["secret"] != "GITLAB_TOKEN" || parsed["env_var"] != "GITLAB_TOKEN" {
		t.Fatalf("secret reference names were redacted: %s", got)
	}
	if parsed["command"] != "git push" {
		t.Fatalf("unrelated args were touched: %s", got)
	}

	msgs[0].ToolCalls[0].Args = `{"path":"a.go","token":"ghp_123456789012345678901234567890"}`
	got = redactMemoryMessages(msgs)[0].ToolCalls[0].Args
	if strings.Contains(got, "ghp_123456789012345678901234567890") {
		t.Fatalf("a real credential value survived in stored args: %s", got)
	}
	if !json.Valid([]byte(got)) {
		t.Fatalf("scrubbed args came back unparseable: %s", got)
	}

	msgs[0].ToolCalls[0].Args = `url=https://oauth2:$GL_TOKEN@gitlab.com cmd=push`
	got = redactMemoryMessages(msgs)[0].ToolCalls[0].Args
	if !strings.Contains(got, "https://oauth2:$GL_TOKEN@gitlab.com") {
		t.Fatalf("a $VAR reference was masked in non-JSON args: %s", got)
	}
}

// Multi-secret reference names survive stored-copy redaction exactly like the
// legacy pair, while a real value elsewhere still scrubs.
func TestMemoryKeepsMultiSecretReferenceNames(t *testing.T) {
	msgs := []sessionstore.Message{{
		Role: llm.RoleAssistant,
		ToolCalls: []sessionstore.ToolCallRef{{
			ID:   "call-5",
			Name: "run_command_with_secret",
			Args: `{"command":"deploy","secrets":["API_KEY","DB_PASS"],"env_vars":["API","DB"],"token":"<redacted>"}`,
		}},
	}}
	got := redactMemoryMessages(msgs)[0].ToolCalls[0].Args
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("stored args unparseable: %s", got)
	}
	secrets, _ := parsed["secrets"].([]any)
	envVars, _ := parsed["env_vars"].([]any)
	if len(secrets) != 2 || secrets[0] != "API_KEY" || secrets[1] != "DB_PASS" ||
		len(envVars) != 2 || envVars[0] != "API" || envVars[1] != "DB" {
		t.Fatalf("multi-secret reference names were redacted: %s", got)
	}
	if strings.Contains(got, "<redacted>") {
		t.Fatalf("a real credential value survived: %s", got)
	}
}
