package compaction

import (
	"path/filepath"
	"testing"
	"time"
)

func TestMatchMemoriesBuildsAndInvalidates(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := archiveCompactor(t)
	c.writeArchive(id, ArchiveEntry{Seq: 7, At: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC), Summary: "Planned the og3.6 streamleap cutover and the bot rebuild order."})

	matches := MatchMemories(dir, "remind me what the streamleap cutover plan was")
	if len(matches) == 0 {
		t.Fatal("expected the archive summary to match")
	}
	if matches[0].Doc.SessionID != id || matches[0].Doc.Seq != 7 {
		t.Fatalf("wrong match: %+v", matches[0].Doc)
	}

	// A new archive entry bumps the document mtime, which invalidates the
	// cached index and makes the next query see the new memory.
	c.writeArchive(id, ArchiveEntry{Seq: 8, At: time.Now().UTC(), Summary: "Fixed the recall tool so entry plus all sessions searches every archive."})
	matches = MatchMemories(dir, "recall tool entry plus all sessions")
	if len(matches) == 0 || matches[0].Doc.Seq != 8 {
		t.Fatalf("the rebuilt index missed the new entry: %+v", matches)
	}

	// A dir with no archives at all stays silent.
	if got := MatchMemories(filepath.Join(dir, "empty"), "anything at all"); len(got) != 0 {
		t.Fatalf("expected silence on an empty dir, got %+v", got)
	}
}
