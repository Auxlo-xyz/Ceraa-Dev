package operation

import (
	"os"
	"strings"
	"testing"
)

// apply:false is the validation pass: the report must name what would happen
// and the file must stay untouched.
func TestBatchDryRunReportsAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "alpha\nbeta\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"apply": false,
		"edits": []map[string]any{
			{"old_text": "alpha", "new_text": "A"},
			{"old_text": "beta", "new_text": "B"},
		},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("dry run reported %s: %s", result.Status, result.Error)
	}
	for _, want := range []string{"dry run", "edit 1: line 1", "edit 2: line 2"} {
		if !strings.Contains(result.Output, want) {
			t.Errorf("output = %q, want %q", result.Output, want)
		}
	}
	content, _ := os.ReadFile(path)
	if string(content) != "alpha\nbeta\n" {
		t.Fatalf("dry run wrote to the file: %q", content)
	}
}

func TestBatchDryRunReportsFailures(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "alpha\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"apply": false,
		"edits": []map[string]any{{"old_text": "missing", "new_text": "x"}},
	})
	if result.Status != StatusFailed {
		t.Fatalf("a dry run with a bad edit reported %s", result.Status)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "alpha\n" {
		t.Fatalf("dry run wrote to the file: %q", content)
	}
}

// Sequential means a later edit sees what an earlier one produced. Resolving
// everything against the original content would fail the second edit here.
func TestBatchEditsApplySequentially(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "one two\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path": path,
		"edits": []map[string]any{
			{"old_text": "one", "new_text": "three"},
			{"old_text": "three two", "new_text": "done"},
		},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("sequential batch reported %s: %s", result.Status, result.Error)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "done\n" {
		t.Fatalf("content = %q", content)
	}
}

func TestBatchReplaceAll(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "x\nx\nx\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"edits": []map[string]any{{"old_text": "x", "new_text": "y", "replace_all": true}},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("replace_all reported %s: %s", result.Status, result.Error)
	}
	if !strings.Contains(result.Output, "3 occurrences") {
		t.Errorf("output = %q, want the replacement count", result.Output)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "y\ny\ny\n" {
		t.Fatalf("content = %q", content)
	}
}

func TestEditLineReplaceAll(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "x x x\n")

	result := runEdit(t, "edit_line", map[string]any{
		"path": path, "old_text": "x", "new_text": "y", "replace_all": true,
	})
	if result.Status != StatusCompleted {
		t.Fatalf("replace_all reported %s: %s", result.Status, result.Error)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "y y y\n" {
		t.Fatalf("content = %q", content)
	}
}

// A range delete is named by its anchors: everything from the start anchor
// through the end anchor goes, including both.
func TestBatchAnchorDeletesRange(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.go", "keep\nfunc bad() {\n\tline\n}\nkeep2\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"edits": []map[string]any{{"start": "func bad() {", "end": "}\n", "new_text": ""}},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("anchor delete reported %s: %s", result.Status, result.Error)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "keep\nkeep2\n" {
		t.Fatalf("content = %q", content)
	}
}

func TestBatchAnchorReplacesRange(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.go", "a\nBEGIN\nold\nEND\nb\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"edits": []map[string]any{{"start": "BEGIN\n", "end": "END\n", "new_text": "new\n"}},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("anchor replace reported %s: %s", result.Status, result.Error)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "a\nnew\nb\n" {
		t.Fatalf("content = %q", content)
	}
}

func TestBatchAnchorNeedsEnd(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "a\nb\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"edits": []map[string]any{{"start": "a", "new_text": ""}},
	})
	if result.Status != StatusFailed {
		t.Fatalf("a start anchor without end reported %s", result.Status)
	}
}

func TestBatchAnchorOccurrencePicksNth(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "BEGIN\n1\nEND\nkeep\nBEGIN\n2\nEND\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"edits": []map[string]any{{"start": "BEGIN", "end": "END\n", "occurrence": 2, "new_text": ""}},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("anchor occurrence reported %s: %s", result.Status, result.Error)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "BEGIN\n1\nEND\nkeep\n" {
		t.Fatalf("content = %q", content)
	}
}

// An edit must not silently overwrite a file that changed after it was read.
func TestEditRefusesAFileChangedSinceRead(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "one\n")
	if result := runEdit(t, "read", map[string]any{"path": path}); result.Status != StatusCompleted {
		t.Fatalf("read reported %s: %s", result.Status, result.Error)
	}

	// A shell command, another process or a second agent writes behind the
	// tools' back.
	if err := os.WriteFile(path, []byte("one changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result := runEdit(t, "edit_line", map[string]any{"path": path, "old_text": "one", "new_text": "two"})
	if result.Status != StatusFailed || !strings.Contains(result.Error, "changed on disk") {
		t.Fatalf("stale edit reported %s: %s", result.Status, result.Error)
	}
	if content, _ := os.ReadFile(path); string(content) != "one changed\n" {
		t.Fatalf("the stale edit still wrote: %q", content)
	}

	// Reading again is the way out.
	if result := runEdit(t, "read", map[string]any{"path": path}); result.Status != StatusCompleted {
		t.Fatalf("re-read reported %s: %s", result.Status, result.Error)
	}
	if result := runEdit(t, "edit_line", map[string]any{"path": path, "old_text": "changed", "new_text": "fresh"}); result.Status != StatusCompleted {
		t.Fatalf("edit after re-read reported %s: %s", result.Status, result.Error)
	}
}

func TestWriteAppendAddsToTheEnd(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "a\n")

	result := runEdit(t, "write", map[string]any{"path": path, "content": "b\n", "mode": "append"})
	if result.Status != StatusCompleted {
		t.Fatalf("append reported %s: %s", result.Status, result.Error)
	}
	if !strings.Contains(result.Output, "appended to "+path) {
		t.Errorf("output = %q, want the resolved path", result.Output)
	}
	content, _ := os.ReadFile(path)
	if string(content) != "a\nb\n" {
		t.Fatalf("content = %q", content)
	}
}

func TestDeleteFileOperation(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "gone\n")

	result := runEdit(t, "delete_file", map[string]any{"path": path})
	if result.Status != StatusCompleted {
		t.Fatalf("delete_file reported %s: %s", result.Status, result.Error)
	}
	if !strings.Contains(result.Output, path) {
		t.Errorf("output = %q, want the resolved path", result.Output)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}
}

// The result names the resolved path, so an edit against the wrong copy of a
// file is visible immediately.
func TestBatchEchoesResolvedPath(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "f.txt", "alpha\n")

	result := runEdit(t, "batch_edit_file", map[string]any{
		"path":  path,
		"edits": []map[string]any{{"old_text": "alpha", "new_text": "beta"}},
	})
	if result.Status != StatusCompleted {
		t.Fatalf("batch reported %s: %s", result.Status, result.Error)
	}
	if !strings.Contains(result.Output, path) {
		t.Errorf("output = %q, want the resolved path", result.Output)
	}
}
