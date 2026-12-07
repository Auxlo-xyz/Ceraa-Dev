package operation

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"ceraa/harness/snapshot"
)

// withTestJournal points the journal at a temp session dir for the test's
// duration and restores the environment after.
func withTestJournal(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SESSION_FILE", dir)
	return dir
}

func TestRollbackRestoresEditedFile(t *testing.T) {
	dir := withTestJournal(t)
	file := filepath.Join(dir, "work.txt")
	if err := os.WriteFile(file, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MarkRollbackBoundary(); err != nil {
		t.Fatal(err)
	}
	captureForRollback(file)
	if err := os.WriteFile(file, []byte("edited once\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	captureForRollback(file)
	if err := os.WriteFile(file, []byte("edited twice\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restored, err := RollbackRecent()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 {
		t.Fatalf("expected 1 restored path, got %v", restored)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "original\n" {
		t.Fatalf("rollback restored %q, want the pre-window content", string(data))
	}
}

func TestRollbackStopsAtBoundary(t *testing.T) {
	dir := withTestJournal(t)
	file := filepath.Join(dir, "work.txt")
	if err := os.WriteFile(file, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	captureForRollback(file)
	if err := os.WriteFile(file, []byte("mutated before boundary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MarkRollbackBoundary(); err != nil {
		t.Fatal(err)
	}
	captureForRollback(file)
	if err := os.WriteFile(file, []byte("mutated after boundary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restored, err := RollbackRecent()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 {
		t.Fatalf("expected 1 restored path, got %v", restored)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "mutated before boundary\n" {
		t.Fatalf("rollback crossed the boundary, file reads %q", string(data))
	}
}

func TestRollbackRestoresDeletedFile(t *testing.T) {
	dir := withTestJournal(t)
	file := filepath.Join(dir, "gone.txt")
	if err := os.WriteFile(file, []byte("here first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MarkRollbackBoundary(); err != nil {
		t.Fatal(err)
	}
	captureForRollback(file)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	restored, err := RollbackRecent()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 {
		t.Fatalf("expected 1 restored path, got %v", restored)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("deleted file not restored: %v", err)
	}
}

func TestRollbackWithNoMutationsIsClean(t *testing.T) {
	withTestJournal(t)
	if err := MarkRollbackBoundary(); err != nil {
		t.Fatal(err)
	}
	restored, err := RollbackRecent()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 {
		t.Fatalf("expected no restores, got %v", restored)
	}
}

var timeBeforeCutoff = time.Now().Add(-72 * time.Hour)

func TestPruneJournalDropsOldCapturesAndSnapFiles(t *testing.T) {
	dir := withTestJournal(t)
	if err := MarkRollbackBoundary(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < journalMaxCaptures+10; i++ {
		captureForRollback(filepath.Join(dir, "spin.txt"))
	}
	lines, err := readJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	captures := 0
	for _, line := range lines {
		if line.Kind == journalCapture {
			captures++
		}
	}
	if captures > journalMaxCaptures {
		t.Fatalf("journal kept %d captures, cap is %d", captures, journalMaxCaptures)
	}
	// Old spin captures have no future, so their snap files leave with them.
	// Age them manually here, since a test run is far younger than the orphan
	// age on its own.
	matches, _ := filepath.Glob(filepath.Join(dir, "*.snap"))
	if len(matches) > 60 {
		for _, match := range matches[:len(matches)-60] {
			_ = os.Chtimes(match, timeBeforeCutoff, timeBeforeCutoff)
		}
		pruneJournal(dir)
		matches, _ = filepath.Glob(filepath.Join(dir, "*.snap"))
		if len(matches) > 61 {
			t.Fatalf("prune left %d snap files", len(matches))
		}
	}
}

func TestCaptureNamedReturnsSnapFile(t *testing.T) {
	dir := withTestJournal(t)
	store, err := snapshot.New(filepath.Join(dir, ".state", "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	entry, name, err := store.CaptureNamed(filepath.Join(dir, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if name == "" {
		t.Fatal("CaptureNamed returned an empty file name")
	}
	if entry.Path == "" {
		t.Fatal("entry carries no path")
	}
}
