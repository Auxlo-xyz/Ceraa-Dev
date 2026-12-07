package coordinator

import (
	"strings"
	"testing"
	"time"

	"ceraa/harness/compaction"
	"ceraa/internal/config"
)

func TestMemoryBlockDedupsAndAgesBackIn(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 3, At: time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC), Memory: "s"}, Score: 2, Topic: "streamleap cutover"},
		}
	}
	first := m.blockFor("dir", config.MemoryQuery{Primary: "what about the cutover"})
	if !strings.Contains(first, "<related-memory>") || !strings.Contains(first, "1 memory match") {
		t.Fatalf("bad block: %q", first)
	}
	if !strings.Contains(first, "- session:tg-a (2026-11-18): streamleap cutover") {
		t.Fatalf("missing topic line: %q", first)
	}
	if !strings.Contains(first, "use recall to see full details") {
		t.Fatalf("missing recall pointer: %q", first)
	}
	if sID, _, hasEntry, ok := compaction.RecallSuggestion(); !ok || sID != "tg-a" || hasEntry {
		t.Fatalf("block with no entry did not suggest the session list: %q %v %v", sID, hasEntry, ok)
	}
	for i := 0; i < memoryCooldownTurns-1; i++ {
		if got := m.blockFor("dir", config.MemoryQuery{Primary: "similar again"}); got != "" {
			t.Fatalf("repeat surfaced within the cooldown: %q", got)
		}
	}
	if got := m.blockFor("dir", config.MemoryQuery{Primary: "again after the cooldown"}); got == "" {
		t.Fatal("the memory never aged back in")
	}
}

func TestMemoryBlockPluralAndCap(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "one"}, Score: 3, Topic: "one"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 2, Memory: "two"}, Score: 2, Topic: "two"},
			{Doc: config.MemoryDoc{SessionID: "tg-c", Seq: 3, Memory: "three"}, Score: 1, Topic: "three"},
		}
	}
	got := m.blockFor("dir", config.MemoryQuery{Primary: "anything"})
	if !strings.Contains(got, "3 memories match") {
		t.Fatalf("bad plural block: %q", got)
	}
	if strings.Count(got, "\n- ") != 3 {
		t.Fatalf("expected three topic lines: %q", got)
	}
}

func TestMemoryBlockSilentWithoutMatches(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	if got := m.blockFor("dir", config.MemoryQuery{Primary: "anything"}); got != "" {
		t.Fatalf("expected silence, got %q", got)
	}
}

func TestMemoryBlockIncludesEntryIndexWhenSet(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{
				Doc: config.MemoryDoc{
					SessionID:  "tg-a",
					Seq:        7,
					EntryIndex: 2,
					HasEntry:   true,
					At:         time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC),
					Memory:     "s",
				},
				Score: 2,
				Topic: "streamleap cutover",
			},
		}
	}
	got := m.blockFor("dir", config.MemoryQuery{Primary: "streamleap cutover"})
	if !strings.Contains(got, "- session:tg-a [entry 2] (2026-11-18): streamleap cutover") {
		t.Fatalf("expected entry index in block line: %q", got)
	}
}

func TestMemoryBlockIncludesNotesAndDedupes(t *testing.T) {
	m := newMemoryMatcher()
	m.notesDir = t.TempDir()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	m.noteMatchFn = func(dir string, q config.MemoryQuery) []config.NoteMatch {
		return []config.NoteMatch{
			{
				Note: config.NoteDoc{
					Slug:      "streamleap",
					Path:      "/workspace/ceraa/notes/streamleap.md",
					UpdatedAt: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
				},
				Score: 2.5,
				Topic: "Run bun install inside workers/api before npx wrangler deploy",
			},
		}
	}
	got := m.blockFor("dir", config.MemoryQuery{Primary: "wrangler deploy"})
	if !strings.Contains(got, "1 note match. use read to see full details:") {
		t.Fatalf("unexpected note-only header: %q", got)
	}
	if !strings.Contains(got, "- note /workspace/ceraa/notes/streamleap.md 2026-11-29: Run bun install inside workers/api") {
		t.Fatalf("missing note line: %q", got)
	}
	if repeat := m.blockFor("dir", config.MemoryQuery{Primary: "wrangler deploy again"}); repeat != "" {
		t.Fatalf("expected cooldown to suppress note repeat, got %q", repeat)
	}
}

func TestMemoryBlockCombinesSessionAndNoteMatches(t *testing.T) {
	m := newMemoryMatcher()
	m.notesDir = t.TempDir()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-1", Seq: 1, At: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)}, Score: 2, Topic: "cutover check"},
			{Doc: config.MemoryDoc{SessionID: "tg-2", Seq: 2}, Score: 1.5, Topic: "second"},
			{Doc: config.MemoryDoc{SessionID: "tg-3", Seq: 3}, Score: 1.0, Topic: "third"},
		}
	}
	m.noteMatchFn = func(dir string, q config.MemoryQuery) []config.NoteMatch {
		return []config.NoteMatch{
			{Note: config.NoteDoc{Slug: "ceraa", Path: "/workspace/ceraa/notes/ceraa.md"}, Score: 3, Topic: "Use go test ./..."},
		}
	}
	got := m.blockFor("dir", config.MemoryQuery{Primary: "cutover test"})
	if !strings.Contains(got, "3 memories match. use recall for sessions or read for notes:") {
		t.Fatalf("unexpected combined header: %q", got)
	}
	if strings.Contains(got, "tg-3") {
		t.Fatalf("combined cap failed to bound session lines alongside notes: %q", got)
	}
}

func TestMemoryBlockDedupsIdenticalLinesAndNamesTheTopMatch(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 3, EntryIndex: 0, HasEntry: true, At: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), Memory: "s"}, Score: 2, Topic: "streamleap cutover"},
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 4, EntryIndex: 1, HasEntry: true, At: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), Memory: "s"}, Score: 1.5, Topic: "streamleap cutover"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 5}, Score: 1, Topic: "second"},
		}
	}
	got := m.blockFor("dir", config.MemoryQuery{Primary: "cutover"})
	if strings.Count(got, "streamleap cutover") != 1 {
		t.Fatalf("identical (session, topic) lines were not deduplicated: %q", got)
	}
	if !strings.Contains(got, "2 memories match") {
		t.Fatalf("deduplicated count not reported: %q", got)
	}
	if !strings.Contains(got, "- session:tg-a [entry 0] (2026-11-28): streamleap cutover") {
		t.Fatalf("top match line missing or mislabeled: %q", got)
	}
	session, entry, hasEntry, ok := compaction.RecallSuggestion()
	if !ok || session != "tg-a" || !hasEntry || entry != 0 {
		t.Fatalf("unexpected suggestion: %q %d %v %v", session, entry, hasEntry, ok)
	}
}

func TestMemoryBlockOnlyCoolsDownWhatItShows(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "one"}, Score: 3, Topic: "one"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 2, Memory: "two"}, Score: 2, Topic: "two"},
			{Doc: config.MemoryDoc{SessionID: "tg-c", Seq: 3, Memory: "three"}, Score: 1, Topic: "three"},
		}
	}
	m.noteMatchFn = func(dir string, q config.MemoryQuery) []config.NoteMatch {
		return []config.NoteMatch{{Note: config.NoteDoc{Slug: "n", Path: "n.md"}, Score: 1, Topic: "note"}}
	}
	first := m.blockFor("dir", config.MemoryQuery{Primary: "anything"})
	if strings.Contains(first, "session:tg-c") {
		t.Fatalf("the cap must drop the third memory: %q", first)
	}
	second := m.blockFor("dir", config.MemoryQuery{Primary: "anything"})
	if !strings.Contains(second, "session:tg-c") {
		t.Fatalf("a memory the cap dropped was never shown and must not cool down: %q", second)
	}
}

func TestMemoryBlockCooldownSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	match := func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "s"}, Score: 2, Topic: "streamleap"}}
	}
	first := newMemoryMatcher()
	first.matchFn = match
	if got := first.blockFor(dir, config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}); got == "" {
		t.Fatal("expected the first block")
	}
	second := newMemoryMatcher()
	second.matchFn = match
	if got := second.blockFor(dir, config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}); got != "" {
		t.Fatalf("the cooldown must survive a restart, got %q", got)
	}
}

// Empty turns count too: a matcher that only ever sees unrelated messages
// still has to burn the persisted countdown down, or a restart resurrects
// the full cooldown forever.
func TestMemoryBlockCooldownBurnsDownOnEmptyTurnsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	match := func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "s"}, Score: 2, Topic: "streamleap"}}
	}
	first := newMemoryMatcher()
	first.matchFn = match
	if got := first.blockFor(dir, config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}); got == "" {
		t.Fatal("expected the first block")
	}
	second := newMemoryMatcher()
	second.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	for i := 0; i < memoryCooldownTurns+1; i++ {
		if got := second.blockFor(dir, config.MemoryQuery{Primary: "unrelated", CurrentSession: "sess-1"}); got != "" {
			t.Fatalf("empty turn produced a block: %q", got)
		}
	}
	third := newMemoryMatcher()
	third.matchFn = match
	if got := third.blockFor(dir, config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}); got == "" {
		t.Fatal("the memory never aged back in after empty turns across a restart")
	}
}
