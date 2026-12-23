package operation

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeInspectTree builds the tree the inspect tests search: matches in a Go
// file, a markdown note, a subdirectory, and traps that must stay invisible
// (.git and node_modules hold matching files).
func writeInspectTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"a.go":              "package a\n\n// TODO: fix me\nfunc A() {}\n",
		"notes.md":          "todo note\n",
		".git/hidden.go":    "TODO hidden\n",
		"node_modules/x.js": "TODO node\n",
		"sub/c.txt":         strings.Repeat("filler\n", 20) + "TODO in c\n",
	}
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunInspectSearchAndReads(t *testing.T) {
	dir := writeInspectTree(t)
	args := map[string]any{
		"search": map[string]any{"pattern": "TODO", "path": dir, "context": 1},
		"reads": []any{
			map[string]any{"path": filepath.Join(dir, "a.go")},
			map[string]any{"path": filepath.Join(dir, "missing.txt")},
		},
	}
	out := runInspect(args, "")
	for _, want := range []string{"a.go", "TODO: fix me", "notes.md", "todo note", "sub/c.txt", "TODO in c"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, gone := range []string{"hidden.go", "x.js"} {
		if strings.Contains(out, gone) {
			t.Errorf("should stay skipped, found %q", gone)
		}
	}
	if !strings.Contains(out, "missing.txt") || !strings.Contains(out, "There is no file at") {
		t.Errorf("the missing read should be reported inline:\n%s", out)
	}
	if !strings.Contains(out, "File "+filepath.Join(dir, "a.go")+", lines 1 to ") {
		t.Errorf("read header missing:\n%s", out)
	}
}

func TestRunInspectSearchGlobAndCap(t *testing.T) {
	dir := writeInspectTree(t)
	args := map[string]any{
		"search": map[string]any{"pattern": "TODO", "path": dir, "glob": "*.go", "max_results": 1},
	}
	out := runInspect(args, "")
	if !strings.Contains(out, "a.go") || strings.Contains(out, "notes.md") {
		t.Errorf("glob filter failed:\n%s", out)
	}
	if !strings.Contains(out, "stopped at the 1-result cap") {
		t.Errorf("cap note missing:\n%s", out)
	}
}

func TestRunInspectSkipsBinaryFiles(t *testing.T) {
	dir := writeInspectTree(t)
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte("TODO\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runInspect(map[string]any{"search": map[string]any{"pattern": "TODO", "path": dir}}, "")
	if strings.Contains(out, "bin.dat") {
		t.Errorf("a binary file should not surface as matches:\n%s", out)
	}
}

func TestRunInspectReads(t *testing.T) {
	dir := writeInspectTree(t)
	var b strings.Builder
	for i := 1; i <= 450; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"reads": []any{
		map[string]any{"path": big},
		map[string]any{"path": big, "offset": 400, "limit": 30},
		map[string]any{"path": dir, "offset": 5},
	}}
	out := runInspect(args, "")
	if !strings.Contains(out, "(first 400 lines shown)") || !strings.Contains(out, "more below: ask for offset 401") {
		t.Errorf("default-cap read missing its notes:\n%s", out)
	}
	if !strings.Contains(out, "lines 400 to 429 of 450") {
		t.Errorf("ranged read header missing:\n%s", out)
	}
	if !strings.Contains(out, "Directory "+dir) {
		t.Errorf("directory read not listed:\n%s", out)
	}
}

func TestRunInspectEmpty(t *testing.T) {
	if out := runInspect(map[string]any{}, ""); out != "Nothing to show." {
		t.Fatalf("empty args produced %q", out)
	}
}

// The tool layer hands the spec reads as []map[string]any while arguments
// decoded straight from JSON carry []any, and Go converts between the two
// never. The assertion that only knew []any silently dropped the whole
// batch, so a reads-only call answered "inspect produced no output".
func TestInspectReadsSurviveTheToolLayerType(t *testing.T) {
	dir := t.TempDir()
	body := "package a\n\nfunc A() {}\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	out := runInspect(map[string]any{
		"reads": []map[string]any{{"path": filepath.Join(dir, "a.go")}},
	}, dir)
	if strings.Contains(out, "no output") {
		t.Fatalf("the tool-layer reads shape was dropped: %q", out)
	}
	if !strings.Contains(out, "Files read") {
		t.Errorf("output = %q, want the reads section", out)
	}
}
