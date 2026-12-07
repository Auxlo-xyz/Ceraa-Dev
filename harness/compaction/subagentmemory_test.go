package compaction

import (
	"testing"
	"time"

	"ceraa/internal/config"
)

// A subagent child folds under its own session id, but its archive is a
// working transcript of the parent's task, not a top-level memory the
// matcher should surface.
func TestMatchMemoriesExcludesSubagentChildren(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	at := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	c.storeMemory(id, MemoryEntry{Seq: 1, At: at, Memory: "Planned the streamleap cutover."})
	c.storeMemory(id+"-sub-explore-1", MemoryEntry{Seq: 1, At: at, Memory: "Subchild zebra protocol walnut route."})

	if got := MatchMemories(dir, config.MemoryQuery{Primary: "subchild zebra protocol walnut"}); len(got) != 0 {
		t.Fatalf("child archive matched memory search: %+v", got)
	}
	matches := MatchMemories(dir, config.MemoryQuery{Primary: "streamleap cutover"})
	if len(matches) == 0 || matches[0].Doc.SessionID != id {
		t.Fatalf("top-level memory missing after child exclusion: %+v", matches)
	}
}
