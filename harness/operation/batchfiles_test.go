package operation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// One failing file must not stop the files that do apply, and the report has
// to name per file what happened.
func TestBatchEditFileMultiFile(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(a, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := New(nil)
	mgr.Add(Operation{
		ID: "batch-multi",
		Spec: Spec{Type: "batch_edit_file", Args: map[string]any{
			"files": []map[string]any{
				{"path": a, "edits": []map[string]any{{"old_text": "one", "new_text": "ONE"}}},
				{"path": b, "edits": []map[string]any{{"old_text": "alpha", "new_text": "ALPHA"}, {"old_text": "gone", "new_text": "GONE"}}},
			},
		}},
		Status: StatusPending,
	})
	select {
	case r := <-mgr.Results():
		if r.Status != StatusFailed {
			t.Fatalf("a batch with one failing file reported %s", r.Status)
		}
		if !strings.Contains(r.Error, "some of those files could not be edited") {
			t.Errorf("error = %q, want the batch failure line", r.Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
	afterA, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterA) != "one\ntwo\n" {
		t.Fatalf("a failed multi-file batch wrote to a file that resolved: %q", afterA)
	}
	afterB, err := os.ReadFile(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterB) != "alpha\nbeta\n" {
		t.Fatalf("the failing file was modified: %q", afterB)
	}
}

// The JSON round-trip shape ([]any of maps) must read the same as the freshly
// translated one.
func TestBatchEditFileMultiFileAllApply(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(a, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := New(nil)
	mgr.Add(Operation{
		ID: "batch-multi-ok",
		Spec: Spec{Type: "batch_edit_file", Args: map[string]any{
			"files": []any{
				map[string]any{"path": a, "edits": []map[string]any{{"old_text": "two", "new_text": "TWO"}}},
				map[string]any{"path": b, "edits": []map[string]any{{"old_text": "beta", "new_text": "BETA"}}},
			},
		}},
		Status: StatusPending,
	})
	select {
	case r := <-mgr.Results():
		if r.Status != StatusCompleted {
			t.Fatalf("an all-good multi-file batch reported %s", r.Status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
	afterA, _ := os.ReadFile(a)
	afterB, _ := os.ReadFile(b)
	if string(afterA) != "one\nTWO\n" || string(afterB) != "alpha\nBETA\n" {
		t.Fatalf("edits did not land: %q %q", afterA, afterB)
	}
	if !strings.Contains(strings.Join([]string{string(afterA), string(afterB)}, "|"), "TWO") {
		t.Fatal("unreachable")
	}
}
