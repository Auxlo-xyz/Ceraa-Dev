package compaction

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/sessionstore"
)

func recallMemoryFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	memory := MemoryFile{
		SessionID: "ses",
		Entries: []MemoryEntry{
			{
				Seq:    10,
				Memory: "## Objective\nFix the index.\n## Errors & Fixes\nThe build failed with exit 3.",
				Discarded: []sessionstore.Message{
					{Role: "user", Content: "fix the index"},
					{Role: "assistant", Content: "on it", ToolCalls: []sessionstore.ToolCallRef{{ID: "c1", Name: "read", Args: `{"path":"types.ts"}`}}},
					{Role: "tool", ToolCallID: "c1", ToolName: "read", ToolResult: "the index is a map"},
				},
			},
			{
				Seq:    20,
				Memory: "## Objective\nShip it.\n## Errors & Fixes\nNone.",
				Discarded: []sessionstore.Message{
					{Role: "user", Content: "ship it"},
				},
			},
		},
	}
	raw, err := json.Marshal(memory)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ses.compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSearchMemoryFindsNewestFirst(t *testing.T) {
	dir := recallMemoryFixture(t)
	out, err := SearchMemory(dir, "ses", "index", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "entry 0") {
		t.Errorf("the hit does not name its entry: %q", out)
	}
	if !strings.Contains(out, "Fix the index") {
		t.Errorf("the memory hit is missing: %q", out)
	}
	if !strings.Contains(out, "the index is a map") {
		t.Errorf("the discarded message hit is missing: %q", out)
	}
}

func TestSearchMemoryIsCaseInsensitive(t *testing.T) {
	dir := recallMemoryFixture(t)
	out, err := SearchMemory(dir, "ses", "BUILD FAILED", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "exit 3") {
		t.Errorf("case-insensitive search missed: %q", out)
	}
}

func TestSearchMemoryReportsNoMatchAndNoMemory(t *testing.T) {
	dir := recallMemoryFixture(t)
	out, err := SearchMemory(dir, "ses", "zebra", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "Nothing in the saved history matches that." {
		t.Errorf("no-match reads %q", out)
	}
	out, err = SearchMemory(dir, "nobody", "index", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "No compactions stored for this session." {
		t.Errorf("missing memory reads %q", out)
	}
}

func TestSearchMemoryRejectsABadPattern(t *testing.T) {
	dir := recallMemoryFixture(t)
	if _, err := SearchMemory(dir, "ses", "([", RecallOptions{}); err == nil {
		t.Error("an invalid regex was accepted")
	}
}

func TestOpenMemoryRendersAnEntryWhole(t *testing.T) {
	dir := recallMemoryFixture(t)
	out, err := OpenMemory(dir, "ses", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Ship it.") || !strings.Contains(out, "ship it") {
		t.Errorf("the opened entry is incomplete: %q", out)
	}
}

func TestOpenMemoryRejectsOutOfRange(t *testing.T) {
	dir := recallMemoryFixture(t)
	if _, err := OpenMemory(dir, "ses", 2); err == nil {
		t.Error("entry 2 of 2 was accepted")
	}
	if _, err := OpenMemory(dir, "ses", -1); err == nil {
		t.Error("a negative entry was accepted")
	}
}

func TestOpenMemorySaysWhenTheHeadWasDropped(t *testing.T) {
	dir := t.TempDir()
	memory := MemoryFile{
		SessionID: "ses",
		Entries:   []MemoryEntry{{Seq: 5, Memory: "## Objective\nShort.", Truncated: true}},
	}
	raw, err := json.Marshal(memory)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ses.compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := OpenMemory(dir, "ses", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "summary above is all that remains") {
		t.Errorf("a dropped head is not marked: %q", out)
	}
}

func writeAllMemory(t *testing.T, dir, id string, entries ...MemoryEntry) {
	t.Helper()
	raw, err := json.Marshal(MemoryFile{SessionID: id, Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+memorySuffix), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestListMemoriesNamesEveryStoredSession(t *testing.T) {
	dir := t.TempDir()
	writeAllMemory(t, dir, "tg-old", MemoryEntry{Seq: 1, Memory: "old", At: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)})
	writeAllMemory(t, dir, "tg-new", MemoryEntry{Seq: 2, Memory: "new", At: time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)})
	out, err := ListMemories(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tg-old: 1 entries") {
		t.Errorf("the entry count is missing: %q", out)
	}
	if strings.Index(out, "tg-new") > strings.Index(out, "tg-old") {
		t.Errorf("the newest session is not listed first: %q", out)
	}
}

func TestListMemoriesEmptyAndMissing(t *testing.T) {
	empty := t.TempDir()
	for _, dir := range []string{empty, filepath.Join(empty, "missing")} {
		out, err := ListMemories(dir)
		if err != nil {
			t.Fatal(err)
		}
		if out != "No compaction memories stored." {
			t.Errorf("an empty memory set reports the wrong line: %q", out)
		}
	}
}

func TestSearchAllMemoriesNamesItsSessions(t *testing.T) {
	dir := t.TempDir()
	writeAllMemory(t, dir, "tg-old", MemoryEntry{Seq: 1, Memory: "## Objective\nFix the index.", At: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)})
	writeAllMemory(t, dir, "tg-new", MemoryEntry{Seq: 2, Memory: "## Errors & Fixes\nthe index is a map", At: time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)})
	out, err := SearchAllMemories(dir, "index")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tg-old entry 0") || !strings.Contains(out, "tg-new entry 0") {
		t.Errorf("the hits do not name their sessions: %q", out)
	}
	if strings.Index(out, "tg-new") > strings.Index(out, "tg-old") {
		t.Errorf("the newest session is not searched first: %q", out)
	}
	if out2, err := SearchAllMemories(dir, "nowhere-at-all"); err != nil || out2 != "No match in any stored session." {
		t.Errorf("a miss reports the wrong line: %q, %v", out2, err)
	}
}

// Skip pages past hits already shown, so a broad pattern's first twenty
// matches do not mask the older ones for good.
func TestSearchMemorySkipPagesPastTheFirstHits(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	var messages []sessionstore.Message
	for i := 0; i < recallHits+5; i++ {
		messages = append(messages, sessionstore.Message{Role: "user", Content: fmt.Sprintf("needle item %d", i)})
	}
	c.storeMemory("ses", MemoryEntry{Kind: MemoryFold, Seq: 1, Discarded: messages})
	page1, err := SearchMemory(dir, "ses", "needle", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page1, "skip set to 20") {
		t.Errorf("a full page did not name the next skip:\n%s", page1)
	}
	page2, err := SearchMemory(dir, "ses", "needle", RecallOptions{Skip: 20})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page2, "item 20") {
		t.Errorf("the second page did not carry the hits past the cap:\n%s", page2)
	}
	if strings.Contains(page2, "item 0\n") && strings.Contains(page2, "item 5") {
		t.Errorf("the second page repeated the first page's hits:\n%s", page2)
	}
}

// Seq bounds narrow the search to the entries they name, so an older
// directive is reachable without paging through the newest.
func TestSearchMemorySeqBoundsNarrowTheEntries(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	c.storeMemory("ses", MemoryEntry{Kind: MemoryFold, Seq: 1, Discarded: []sessionstore.Message{{Role: "user", Content: "old directive zebras"}}})
	c.storeMemory("ses", MemoryEntry{Kind: MemoryFold, Seq: 2, Discarded: []sessionstore.Message{{Role: "user", Content: "new directive zebras"}}})
	got, err := SearchMemory(dir, "ses", "zebras", RecallOptions{BeforeSeq: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "old directive") || strings.Contains(got, "new directive") {
		t.Errorf("before_seq did not bound the search:\n%s", got)
	}
	got, err = SearchMemory(dir, "ses", "zebras", RecallOptions{AfterSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "new directive") || strings.Contains(got, "old directive") {
		t.Errorf("after_seq did not bound the search:\n%s", got)
	}
}

// A role filter keeps only the speaker's lines.
func TestSearchMemoryRoleFilter(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	c.storeMemory("ses", MemoryEntry{Kind: MemoryFold, Seq: 1, Discarded: []sessionstore.Message{
		{Role: "user", Content: "zebras from the user"},
		{Role: "assistant", Content: "zebras from the assistant"},
	}})
	got, err := SearchMemory(dir, "ses", "zebras", RecallOptions{Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "[user]") || strings.Contains(got, "assistant") {
		t.Errorf("the role filter did not hold:\n%s", got)
	}
}

// A "user" role filter must still reach the directives a fold recorded in its
// memory block: that text is the only place stored user text survives, and
// hiding it makes the filter useless for finding the user's own standing
// instructions. A "tool" filter stays strict: memory lines are not tool
// lines.
func TestSearchMemoryUserRoleReachesMemoryDirectives(t *testing.T) {
	dir := recallMemoryFixture(t)
	out, err := SearchMemory(dir, "ses", "exit 3", RecallOptions{Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "exit 3") || !strings.Contains(out, "memory, seq 10") {
		t.Errorf("role user lost the memory-line hit: %s", out)
	}
	if out2, err := SearchMemory(dir, "ses", "exit 3", RecallOptions{Role: "tool"}); err != nil || strings.Contains(out2, "exit 3") {
		t.Errorf("role tool caught a memory line: %q %v", out2, err)
	}
}

// One entry carrying more matching lines than the hit cap must not emit past
// the cap: the loops stop at it, and the note counts only what showed.
func TestSearchAllMemoriesStopsAtTheHitCap(t *testing.T) {
	dir := t.TempDir()
	var memory []string
	for i := 0; i < 25; i++ {
		memory = append(memory, fmt.Sprintf("needle line %d.", i))
	}
	writeAllMemory(t, dir, "tg-cap", MemoryEntry{Seq: 1, Memory: strings.Join(memory, "\n"), At: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)})
	out, err := SearchAllMemories(dir, "needle")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out, "needle line"); n != recallHits {
		t.Errorf("emitted %d hits, want %d", n, recallHits)
	}
	if !strings.Contains(out, "Newest 20 hits shown") {
		t.Errorf("cap note missing: %s", out)
	}
}

func TestSearchAllMemoriesStreamsNewestFirstViaFaze(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir}
	c.storeMemory("tg-old", MemoryEntry{
		Seq:       1,
		At:        time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC),
		Memory:    "Old aurora deployment checklist.",
		Discarded: []sessionstore.Message{{Role: "user", Content: "check aurora rollouts"}},
	})
	c.storeMemory("tg-new", MemoryEntry{
		Seq:       2,
		At:        time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC),
		Memory:    "New aurora verification pass.",
		Discarded: []sessionstore.Message{{Role: "tool", ToolName: "bash", ToolResult: "aurora health ok"}},
	})
	listed, err := ListMemories(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(listed, "tg-new") > strings.Index(listed, "tg-old") {
		t.Fatalf("expected tg-new listed before tg-old: %q", listed)
	}
	found, err := SearchAllMemories(dir, "aurora")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(found, "tg-new entry 0") || !strings.Contains(found, "tg-old entry 0") {
		t.Fatalf("expected hits from both sessions: %q", found)
	}
	if strings.Index(found, "tg-new") > strings.Index(found, "tg-old") {
		t.Fatalf("expected tg-new hits before tg-old: %q", found)
	}
}

// The suggestion used to be one process-global slot: a bare recall in one
// chat opened the top match from another chat's block. It is keyed by the
// session the block was shown in now.
func TestRecallSuggestionIsKeyedBySession(t *testing.T) {
	ClearRecallSuggestion("")
	defer ClearRecallSuggestion("")
	NoteRecallSuggestion("chat-a", "ses-9", 2, true)
	NoteRecallSuggestion("chat-b", "ses-7", 0, false)

	if sID, entry, hasEntry, ok := RecallSuggestion("chat-a"); !ok || sID != "ses-9" || entry != 2 || !hasEntry {
		t.Fatalf("chat-a suggestion = %q %d %v %v", sID, entry, hasEntry, ok)
	}
	if sID, _, hasEntry, ok := RecallSuggestion("chat-b"); !ok || sID != "ses-7" || hasEntry {
		t.Fatalf("chat-b suggestion = %q %v %v", sID, hasEntry, ok)
	}
	if _, _, _, ok := RecallSuggestion("chat-c"); ok {
		t.Fatal("a session with no block read another session's suggestion")
	}
	if _, _, _, ok := RecallSuggestion(""); ok {
		t.Fatal("an unscoped read returned a suggestion")
	}
	// Recording for one session does not disturb another, and clearing
	// one leaves the rest standing.
	NoteRecallSuggestion("chat-a", "ses-10", 1, true)
	ClearRecallSuggestion("chat-b")
	if sID, _, _, ok := RecallSuggestion("chat-a"); !ok || sID != "ses-10" {
		t.Fatalf("chat-a suggestion after clear of chat-b = %q %v", sID, ok)
	}
	if _, _, _, ok := RecallSuggestion("chat-b"); ok {
		t.Fatal("cleared suggestion still readable")
	}
	// An empty owner records nothing.
	NoteRecallSuggestion("", "ses-11", 0, true)
	if _, _, _, ok := RecallSuggestion(""); ok {
		t.Fatal("empty-owner suggestion was recorded")
	}
}
