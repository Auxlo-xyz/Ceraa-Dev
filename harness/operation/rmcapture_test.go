package operation

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// withRmJournal points the snapshot journal at a temp dir via the env
// name snapshotDir actually reads.
func withRmJournal(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CERAA_SESSION_FILE", dir)
	return dir
}

func writeRmFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRmCapturePlainAndRollbackRestores(t *testing.T) {
	withRmJournal(t)
	work := t.TempDir()
	file := filepath.Join(work, "gone.txt")
	writeRmFile(t, file, "here first\n")
	if err := MarkRollbackBoundaryForSession("sess-rm"); err != nil {
		t.Fatal(err)
	}
	captureRmTargets("rm gone.txt", work, "sess-rm")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	restored, err := RollbackRecentForSession("sess-rm")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 || restored[0] != file {
		t.Fatalf("restored = %v, want [%s]", restored, file)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "here first\n" {
		t.Fatalf("restored content = %q, err = %v", data, err)
	}
}

func TestRmCaptureChainedCdAndFlags(t *testing.T) {
	withRmJournal(t)
	work := t.TempDir()
	sub := filepath.Join(work, "sub")
	file := filepath.Join(sub, "deep.txt")
	other := filepath.Join(work, "other.txt")
	writeRmFile(t, file, "deep\n")
	writeRmFile(t, other, "other\n")
	if err := MarkRollbackBoundaryForSession("sess-chain"); err != nil {
		t.Fatal(err)
	}
	captureRmTargets("cd sub && rm -f deep.txt; rm -- "+other, work, "sess-chain")
	_ = os.Remove(file)
	_ = os.Remove(other)
	restored, err := RollbackRecentForSession("sess-chain")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 2 {
		t.Fatalf("restored = %v, want both files", restored)
	}
	for _, p := range []string{file, other} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s not restored: %v", p, err)
		}
	}
}

func TestRmCaptureRecursiveFileAndTree(t *testing.T) {
	withRmJournal(t)
	work := t.TempDir()
	file := filepath.Join(work, "single.txt")
	tree := filepath.Join(work, "tree")
	nested := filepath.Join(tree, "a", "b.txt")
	writeRmFile(t, file, "single\n")
	writeRmFile(t, nested, "nested\n")
	writeRmFile(t, filepath.Join(tree, "top.txt"), "top\n")
	if err := MarkRollbackBoundaryForSession("sess-rf"); err != nil {
		t.Fatal(err)
	}
	captureRmTargets("rm -rf single.txt tree", work, "sess-rf")
	_ = os.Remove(file)
	_ = os.RemoveAll(tree)
	restored, err := RollbackRecentForSession("sess-rf")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 3 {
		t.Fatalf("restored = %v, want single plus two tree files", restored)
	}
	data, err := os.ReadFile(nested)
	if err != nil || string(data) != "nested\n" {
		t.Fatalf("nested restored = %q, err = %v", data, err)
	}
}

func TestRmCaptureGlobAndQuoted(t *testing.T) {
	withRmJournal(t)
	work := t.TempDir()
	a := filepath.Join(work, "a.log")
	b := filepath.Join(work, "b.log")
	keep := filepath.Join(work, "keep.txt")
	spaced := filepath.Join(work, "with space.txt")
	writeRmFile(t, a, "a\n")
	writeRmFile(t, b, "b\n")
	writeRmFile(t, keep, "keep\n")
	writeRmFile(t, spaced, "spaced\n")
	if err := MarkRollbackBoundaryForSession("sess-glob"); err != nil {
		t.Fatal(err)
	}
	captureRmTargets(`rm *.log "with space.txt"`, work, "sess-glob")
	_ = os.Remove(a)
	_ = os.Remove(b)
	_ = os.Remove(spaced)
	restored, err := RollbackRecentForSession("sess-glob")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 3 {
		t.Fatalf("restored = %v, want both logs and the spaced file, not keep.txt", restored)
	}
}

func TestRmCaptureSkipsUnparseable(t *testing.T) {
	withRmJournal(t)
	work := t.TempDir()
	file := filepath.Join(work, "victim.txt")
	writeRmFile(t, file, "victim\n")
	if err := MarkRollbackBoundaryForSession("sess-skip"); err != nil {
		t.Fatal(err)
	}
	// Variable target, sudo shape, and a non-rm command capture nothing.
	captureRmTargets("rm $TARGET", work, "sess-skip")
	captureRmTargets("sudo rm victim.txt", work, "sess-skip")
	captureRmTargets("echo rm victim.txt", work, "sess-skip")
	_ = os.Remove(file)
	restored, err := RollbackRecentForSession("sess-skip")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 0 {
		t.Fatalf("restored = %v, want nothing captured", restored)
	}
}

// TestRmCaptureThroughShellDispatch proves the hook fires on the real
// shell operation path, not only when called directly.
func TestRmCaptureThroughShellDispatch(t *testing.T) {
	withRmJournal(t)
	work := t.TempDir()
	file := filepath.Join(work, "dispatch.txt")
	writeRmFile(t, file, "via dispatch\n")
	if err := MarkRollbackBoundaryForSession("sess-dispatch"); err != nil {
		t.Fatal(err)
	}
	manager := &LocalManager{results: make(chan ResultEvent, 4), cancels: map[string]cancelEntry{}}
	result := manager.dispatch(context.Background(), Operation{
		ID: "op-rm",
		Spec: Spec{Type: "shell", Args: map[string]any{
			"command":    "rm dispatch.txt",
			"workdir":    work,
			"session_id": "sess-dispatch",
		}},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("status = %v, error = %q output = %q", result.Status, result.Error, result.Output)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("file still exists after rm, stat err = %v", err)
	}
	restored, err := RollbackRecentForSession("sess-dispatch")
	if err != nil {
		t.Fatal(err)
	}
	if len(restored) != 1 {
		t.Fatalf("restored = %v, want the dispatched rm target", restored)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "via dispatch\n" {
		t.Fatalf("restored content = %q, err = %v", data, err)
	}
}
