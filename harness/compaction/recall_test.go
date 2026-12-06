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

func recallArchiveFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	archive := ArchiveFile{
		SessionID: "ses",
		Entries: []ArchiveEntry{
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
	raw, err := json.Marshal(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ses.compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSearchArchiveFindsNewestFirst(t *testing.T) {
	dir := recallArchiveFixture(t)
	out, err := SearchArchive(dir, "ses", "index", RecallOptions{})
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

func TestSearchArchiveIsCaseInsensitive(t *testing.T) {
	dir := recallArchiveFixture(t)
	out, err := SearchArchive(dir, "ses", "BUILD FAILED", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "exit 3") {
		t.Errorf("case-insensitive search missed: %q", out)
	}
}

func TestSearchArchiveReportsNoMatchAndNoArchive(t *testing.T) {
	dir := recallArchiveFixture(t)
	out, err := SearchArchive(dir, "ses", "zebra", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "No match in the archived history." {
		t.Errorf("no-match reads %q", out)
	}
	out, err = SearchArchive(dir, "nobody", "index", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "No compactions archived for this session." {
		t.Errorf("missing archive reads %q", out)
	}
}

func TestSearchArchiveRejectsABadPattern(t *testing.T) {
	dir := recallArchiveFixture(t)
	if _, err := SearchArchive(dir, "ses", "([", RecallOptions{}); err == nil {
		t.Error("an invalid regex was accepted")
	}
}

func TestOpenArchiveRendersAnEntryWhole(t *testing.T) {
	dir := recallArchiveFixture(t)
	out, err := OpenArchive(dir, "ses", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Ship it.") || !strings.Contains(out, "ship it") {
		t.Errorf("the opened entry is incomplete: %q", out)
	}
}

func TestOpenArchiveRejectsOutOfRange(t *testing.T) {
	dir := recallArchiveFixture(t)
	if _, err := OpenArchive(dir, "ses", 2); err == nil {
		t.Error("entry 2 of 2 was accepted")
	}
	if _, err := OpenArchive(dir, "ses", -1); err == nil {
		t.Error("a negative entry was accepted")
	}
}

func TestOpenArchiveSaysWhenTheHeadWasDropped(t *testing.T) {
	dir := t.TempDir()
	archive := ArchiveFile{
		SessionID: "ses",
		Entries:   []ArchiveEntry{{Seq: 5, Memory: "## Objective\nShort.", Truncated: true}},
	}
	raw, err := json.Marshal(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ses.compacted.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := OpenArchive(dir, "ses", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "dropped for size") {
		t.Errorf("a dropped head is not marked: %q", out)
	}
}

func writeAllArchive(t *testing.T, dir, id string, entries ...ArchiveEntry) {
	t.Helper()
	raw, err := json.Marshal(ArchiveFile{SessionID: id, Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+archiveSuffix), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestListMemoriesNamesEveryStoredSession(t *testing.T) {
	dir := t.TempDir()
	writeAllArchive(t, dir, "tg-old", ArchiveEntry{Seq: 1, Memory: "old", At: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)})
	writeAllArchive(t, dir, "tg-new", ArchiveEntry{Seq: 2, Memory: "new", At: time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)})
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
		if out != "No compaction archives stored." {
			t.Errorf("an empty archive set reports the wrong line: %q", out)
		}
	}
}

func TestSearchAllMemoriesNamesItsSessions(t *testing.T) {
	dir := t.TempDir()
	writeAllArchive(t, dir, "tg-old", ArchiveEntry{Seq: 1, Memory: "## Objective\nFix the index.", At: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)})
	writeAllArchive(t, dir, "tg-new", ArchiveEntry{Seq: 2, Memory: "## Errors & Fixes\nthe index is a map", At: time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)})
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
	if out2, err := SearchAllMemories(dir, "nowhere-at-all"); err != nil || out2 != "No match in any archived session." {
		t.Errorf("a miss reports the wrong line: %q, %v", out2, err)
	}
}

// Skip pages past hits already shown, so a broad pattern's first twenty
// matches do not mask the older ones for good.
func TestSearchArchiveSkipPagesPastTheFirstHits(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, ArchiveDir: dir}
	var messages []sessionstore.Message
	for i := 0; i < recallHits+5; i++ {
		messages = append(messages, sessionstore.Message{Role: "user", Content: fmt.Sprintf("needle item %d", i)})
	}
	c.writeArchive("ses", ArchiveEntry{Kind: ArchiveFold, Seq: 1, Discarded: messages})
	page1, err := SearchArchive(dir, "ses", "needle", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(page1, "skip:20") {
		t.Errorf("a full page did not name the next skip:\n%s", page1)
	}
	page2, err := SearchArchive(dir, "ses", "needle", RecallOptions{Skip: 20})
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
func TestSearchArchiveSeqBoundsNarrowTheEntries(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, ArchiveDir: dir}
	c.writeArchive("ses", ArchiveEntry{Kind: ArchiveFold, Seq: 1, Discarded: []sessionstore.Message{{Role: "user", Content: "old directive zebras"}}})
	c.writeArchive("ses", ArchiveEntry{Kind: ArchiveFold, Seq: 2, Discarded: []sessionstore.Message{{Role: "user", Content: "new directive zebras"}}})
	got, err := SearchArchive(dir, "ses", "zebras", RecallOptions{BeforeSeq: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "old directive") || strings.Contains(got, "new directive") {
		t.Errorf("before_seq did not bound the search:\n%s", got)
	}
	got, err = SearchArchive(dir, "ses", "zebras", RecallOptions{AfterSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "new directive") || strings.Contains(got, "old directive") {
		t.Errorf("after_seq did not bound the search:\n%s", got)
	}
}

// A role filter keeps only the speaker's lines.
func TestSearchArchiveRoleFilter(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, ArchiveDir: dir}
	c.writeArchive("ses", ArchiveEntry{Kind: ArchiveFold, Seq: 1, Discarded: []sessionstore.Message{
		{Role: "user", Content: "zebras from the user"},
		{Role: "assistant", Content: "zebras from the assistant"},
	}})
	got, err := SearchArchive(dir, "ses", "zebras", RecallOptions{Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "[user]") || strings.Contains(got, "assistant") {
		t.Errorf("the role filter did not hold:\n%s", got)
	}
}

// A "user" role filter must still reach the directives a fold recorded in its
// memory block: that text is the only place archived user text survives, and
// hiding it makes the filter useless for finding the user's own standing
// instructions. A "tool" filter stays strict: memory lines are not tool
// lines.
func TestSearchArchiveUserRoleReachesMemoryDirectives(t *testing.T) {
	dir := recallArchiveFixture(t)
	out, err := SearchArchive(dir, "ses", "exit 3", RecallOptions{Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "exit 3") || !strings.Contains(out, "memory, seq 10") {
		t.Errorf("role user lost the memory-line hit: %s", out)
	}
	if out2, err := SearchArchive(dir, "ses", "exit 3", RecallOptions{Role: "tool"}); err != nil || strings.Contains(out2, "exit 3") {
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
	writeAllArchive(t, dir, "tg-cap", ArchiveEntry{Seq: 1, Memory: strings.Join(memory, "\n"), At: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)})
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
	c := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, ArchiveDir: dir}
	c.writeArchive("tg-old", ArchiveEntry{
		Seq:       1,
		At:        time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC),
		Memory:    "Old aurora deployment checklist.",
		Discarded: []sessionstore.Message{{Role: "user", Content: "check aurora rollouts"}},
	})
	c.writeArchive("tg-new", ArchiveEntry{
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
