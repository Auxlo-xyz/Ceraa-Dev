package compaction

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/sessiondb"
)

func TestMatchMemoriesBuildsAndInvalidates(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	c.storeMemory(id, MemoryEntry{Seq: 7, At: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC), Memory: "Planned the og3.6 streamleap cutover and the bot rebuild order."})

	matches := MatchMemories(dir, config.MemoryQuery{Primary: "remind me what the streamleap cutover plan was"})
	if len(matches) == 0 {
		t.Fatal("expected the memory memory to match")
	}
	if matches[0].Doc.SessionID != id || matches[0].Doc.Seq != 7 {
		t.Fatalf("wrong match: %+v", matches[0].Doc)
	}

	// A new memory entry bumps the document mtime, which invalidates the
	// cached index and makes the next query see the new memory.
	c.storeMemory(id, MemoryEntry{Seq: 8, At: time.Now().UTC(), Memory: "Fixed the recall tool so entry plus all sessions searches every memory."})
	matches = MatchMemories(dir, config.MemoryQuery{Primary: "recall tool entry plus all sessions"})
	if len(matches) == 0 || matches[0].Doc.Seq != 8 {
		t.Fatalf("the rebuilt index missed the new entry: %+v", matches)
	}

	// A dir with no memories at all stays silent.
	if got := MatchMemories(filepath.Join(dir, "empty"), config.MemoryQuery{Primary: "anything at all"}); len(got) != 0 {
		t.Fatalf("expected silence on an empty dir, got %+v", got)
	}
}

func TestMatchMemoriesStripsPromptBoilerplate(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	c.storeMemory(id, MemoryEntry{Seq: 1, At: time.Now().UTC(), Memory: "Record what you need to remember from everything above. You will continue this same work with only this note.\nReply with the memory and nothing else: do not call a tool.\nCurrent task: write this memory only.\nPlanned the og3.6 streamleap cutover."})

	matches := MatchMemories(dir, config.MemoryQuery{Primary: "streamleap cutover"})
	if len(matches) == 0 {
		t.Fatal("expected the memory to match")
	}
	if got := matches[0].Doc.Memory; got != "Planned the og3.6 streamleap cutover." {
		t.Fatalf("the prompt boilerplate survived the strip: %q", got)
	}
	if strings.Contains(matches[0].Topic, "remember") || strings.Contains(matches[0].Topic, "memory and nothing") {
		t.Fatalf("the topic quoted the prompt, not the memory: %q", matches[0].Topic)
	}
}

func TestDiscardedExtractKeepsUserTurnsAndToolNouns(t *testing.T) {
	msgs := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "  fix the   streamleap  cutover  plan  "},
		{Role: llm.RoleAssistant, ToolCalls: []sessionstore.ToolCallRef{{Name: "edit", Args: `{"path":"/ceraa/skills/x.md","note":"ignored"}`}}},
		{Role: llm.RoleTool, ToolName: "edit"},
		{Role: llm.RoleAssistant, Content: "The cutover went well and the providers swapped."},
	}
	got := discardedExtract(msgs)
	if want := "fix the streamleap cutover plan\nedit\n/ceraa/skills/x.md\nedit"; got != want {
		t.Fatalf("wrong extract: %q", got)
	}
	if !strings.Contains(got, "/ceraa/skills/x.md") || strings.Contains(got, "went well") {
		t.Fatalf("extract must keep commands and paths, not assistant prose: %q", got)
	}
	// Most folds pass the old 4 KB cap; the extract budget is 16 KB so a
	// long fold keeps its later turns indexed, not just its opening.
	var many []sessionstore.Message
	for i := 0; i < 200; i++ {
		many = append(many, sessionstore.Message{Role: llm.RoleUser,
			Content: strings.Repeat("streamleap cutover detail ", 8)})
	}
	if got := discardedExtract(many); len(got) <= 4096 || len(got) > discardedExtractMax {
		t.Fatalf("extract length %d, want past 4096 and within %d", len(got), discardedExtractMax)
	}
}

func TestMatchMemoriesUsesMemidxIncrementalAndBackfills(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	c1 := &Compactor{Settings: DefaultSettings(), ContextLimit: MaxTotalTokens, MemoryDir: dir, WorkDir: "ceraa"}
	c1.storeMemory("ses-a", MemoryEntry{
		Seq:       1,
		At:        time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC),
		Memory:    "First entry about streamleap cutover orchestration.",
		Discarded: []sessionstore.Message{{Role: llm.RoleUser, Content: "check streamleap cutover"}},
	})
	c1.storeMemory("ses-b", MemoryEntry{
		Seq:    2,
		At:     time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC),
		Memory: "Second session about faze document retention and compaction.",
	})
	// memory-index should exist alongside memory without touching legacy JSON files.
	if raw, ok, err := sessiondb.DocGet(memoryIndexDocName(dir, "ses-a")); err != nil || !ok || len(raw) == 0 {
		t.Fatalf("expected memory-index to be written for ses-a: ok=%v err=%v", ok, err)
	}
	matches := MatchMemories(dir, config.MemoryQuery{Primary: "streamleap cutover", WorkDir: "ceraa"})
	if len(matches) == 0 || !matches[0].Doc.HasEntry || matches[0].Doc.EntryIndex != 0 || matches[0].Doc.WorkDir != "ceraa" {
		t.Fatalf("expected EntryIndex/WorkDir populated from memory-index: %+v", matches)
	}
	// Removing memory-index and updating ses-a must fall back cleanly to ReadMemory
	// and backfill memory-index while preserving unchanged ses-b from incremental cache.
	_ = sessiondb.DocDelete(memoryIndexDocName(dir, "ses-a"))
	c1.storeMemory("ses-a", MemoryEntry{
		Seq:    3,
		At:     time.Now().UTC(),
		Memory: "Second entry covering inverted index recall optimization.",
	})
	matches = MatchMemories(dir, config.MemoryQuery{Primary: "inverted index recall optimization", WorkDir: "ceraa"})
	if len(matches) == 0 || matches[0].Doc.Seq != 3 || !matches[0].Doc.HasEntry || matches[0].Doc.EntryIndex != 1 {
		t.Fatalf("expected entry index 1 on incremental rebuild: %+v", matches)
	}
	matchesB := MatchMemories(dir, config.MemoryQuery{Primary: "faze document retention compaction"})
	if len(matchesB) == 0 || matchesB[0].Doc.SessionID != "ses-b" {
		t.Fatalf("expected unchanged ses-b to remain matched after incremental rebuild: %+v", matchesB)
	}
}

func TestStripRelatedMemory(t *testing.T) {
	block := "<related-memory>\n1 memory match. use recall for sessions or read for notes:\n- session:tg-1 [entry 23] (2026-12-03): batch_edit_file hardening\n</related-memory>\n\n"
	cases := []struct{ in, want string }{
		{block + "fix the parser", " fix the parser"},
		{"before " + block + "after", "before   after"},
		{strings.Replace(block, "</related-memory>", "", 1) + "rest", ""},
		{"no block here", "no block here"},
	}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	for _, c := range cases {
		if got := norm(StripRelatedMemory(c.in)); got != norm(c.want) {
			t.Fatalf("StripRelatedMemory(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestStoredMemoryDropsInjectedRecall(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	block := "<related-memory>\n- note /notes/a.md 2026-12-04: uniqmarker topic\n</related-memory>"
	c.storeMemory(id, MemoryEntry{Seq: 7, At: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC), Memory: block + "\nPlanned the og3.6 streamleap cutover and the bot rebuild order.", Discarded: []sessionstore.Message{{Role: "user", Content: block + "\nwhat did we decide"}}})
	if matches := MatchMemories(dir, config.MemoryQuery{Primary: "uniqmarker"}); len(matches) != 0 {
		t.Fatalf("an injected recall block must not be matchable memory: %+v", matches)
	}
	idx := toMemoryIndexEntry(MemoryEntry{Memory: block + "\nkeep me", Discarded: []sessionstore.Message{{Role: "user", Content: block + "\nkeep this too"}}})
	if strings.Contains(idx.Memory, "related-memory") || strings.Contains(idx.Discarded, "related-memory") {
		t.Fatalf("index entry still carries the injected block: %+v", idx)
	}
	if !strings.Contains(idx.Memory, "keep me") || !strings.Contains(idx.Discarded, "keep this too") {
		t.Fatalf("stripping must keep the real text: %+v", idx)
	}
}
