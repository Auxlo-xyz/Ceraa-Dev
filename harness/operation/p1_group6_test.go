package operation

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRollbackIsSessionScoped(t *testing.T) {
	dir := withTestJournal(t)
	fileA := filepath.Join(dir, "a.txt")
	fileB := filepath.Join(dir, "b.txt")
	for _, f := range []string{fileA, fileB} {
		if err := os.WriteFile(f, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := MarkRollbackBoundaryForSession("sess-a"); err != nil {
		t.Fatal(err)
	}
	if err := MarkRollbackBoundaryForSession("sess-b"); err != nil {
		t.Fatal(err)
	}
	captureForRollback(fileA, "sess-a")
	captureForRollback(fileB, "sess-b")
	for _, f := range []string{fileA, fileB} {
		if err := os.WriteFile(f, []byte("edited"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	restored, err := RollbackRecentForSession("sess-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 || restored[0] != fileA {
		t.Fatalf("restored = %v, want only sess-a file", restored)
	}
	if data, _ := os.ReadFile(fileB); string(data) != "edited" {
		t.Fatalf("cross-session rollback touched b.txt: %q", data)
	}
	if restored, err := RollbackRecentForSession("sess-unknown"); err != nil || len(restored) != 0 {
		t.Fatalf("unknown session rollback = %v, %v", restored, err)
	}
}
