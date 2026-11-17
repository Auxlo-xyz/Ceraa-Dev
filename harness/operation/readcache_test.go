package operation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readDedupResult queues one read and waits for its result, so each read is
// settled before the next is queued and the cache sees the calls in order.
func readDedupResult(t *testing.T, m *LocalManager, op Operation) ResultEvent {
	t.Helper()
	m.Add(op)
	select {
	case r := <-m.Results():
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no result")
		return ResultEvent{}
	}
}

func readDedupOp(path string, stateKey string, args map[string]any) Operation {
	if args == nil {
		args = map[string]any{}
	}
	args["path"] = path
	return Operation{ID: "r", StateKey: stateKey, Spec: Spec{Type: "read", Args: args}, Status: StatusRunning}
}

// TestReadUnchangedFileDeduplicates pins the whole loop: first read serves
// content, a repeat of the same range serves a stub, a new range reads, and
// a changed file reads in full again.
func TestReadUnchangedFileDeduplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(path, []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manager := &LocalManager{results: make(chan ResultEvent, 4), cancels: map[string]cancelEntry{}}

	first := readDedupResult(t, manager, readDedupOp(path, "s1", nil))
	if first.Status != StatusCompleted || !strings.Contains(first.Output, "alpha") {
		t.Fatalf("first read should serve content: %v %q", first.Status, first.Output)
	}

	second := readDedupResult(t, manager, readDedupOp(path, "s1", nil))
	if second.Status != StatusCompleted || !strings.Contains(second.Output, "unchanged") {
		t.Fatalf("repeat full read should be a stub: %v %q", second.Status, second.Output)
	}
	if strings.Contains(second.Output, "alpha") {
		t.Fatalf("stub must not carry content: %q", second.Output)
	}
	if strings.Count(second.Output, "\n") > 1 {
		t.Fatalf("stub must be one line: %q", second.Output)
	}

	third := readDedupResult(t, manager, readDedupOp(path, "s1", map[string]any{"offset": 2, "limit": 1}))
	if third.Status != StatusCompleted || !strings.Contains(third.Output, "beta") {
		t.Fatalf("a new range still reads: %v %q", third.Status, third.Output)
	}

	fourth := readDedupResult(t, manager, readDedupOp(path, "s1", map[string]any{"offset": 2, "limit": 1}))
	if fourth.Status != StatusCompleted || !strings.Contains(fourth.Output, "unchanged") || strings.Contains(fourth.Output, "beta") {
		t.Fatalf("repeat of the same range should be a stub: %v %q", fourth.Status, fourth.Output)
	}

	if err := os.WriteFile(path, []byte("delta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifth := readDedupResult(t, manager, readDedupOp(path, "s1", nil))
	if fifth.Status != StatusCompleted || !strings.Contains(fifth.Output, "delta") {
		t.Fatalf("a changed file reads in full again: %v %q", fifth.Status, fifth.Output)
	}
}

// TestReadDedupIsPerSession keeps "your previous read" true: a second
// session reading the same unchanged file gets content, not a stub about a
// read it never made.
func TestReadDedupIsPerSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manager := &LocalManager{results: make(chan ResultEvent, 4), cancels: map[string]cancelEntry{}}

	readDedupResult(t, manager, readDedupOp(path, "session-a", nil))
	other := readDedupResult(t, manager, readDedupOp(path, "session-b", nil))
	if other.Status != StatusCompleted || !strings.Contains(other.Output, "one") || strings.Contains(other.Output, "unchanged") {
		t.Fatalf("another session reads content, not a stub: %v %q", other.Status, other.Output)
	}
}
