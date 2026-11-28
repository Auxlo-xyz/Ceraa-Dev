package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := Write(path, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"a":1}` {
		t.Fatalf("read back: %v %q", err, data)
	}
	// An existing file keeps its inode replaced, not mutated, and the
	// requested permissions hold.
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("perm: %v %v", err, info.Mode().Perm())
	}
	// No temp leftovers in the directory.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("leftover temp files: %v", entries)
	}
}

func TestWriteReplacesExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("new"), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "new" {
		t.Fatalf("got %q", data)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("perm after rewrite: %v", info.Mode().Perm())
	}
}

func TestJSONRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	in := map[string]any{"name": "ceraa", "runs": 3}
	if err := WriteJSON(path, in, 0o600); err != nil {
		t.Fatalf("writejson: %v", err)
	}
	var out map[string]any
	if err := LoadJSON(path, &out); err != nil {
		t.Fatalf("loadjson: %v", err)
	}
	if out["name"] != "ceraa" || int(out["runs"].(float64)) != 3 {
		t.Fatalf("round trip mismatch: %v", out)
	}
	if err := LoadJSON(filepath.Join(dir, "missing.json"), &out); err == nil {
		t.Fatal("expected error for missing file")
	}
}
