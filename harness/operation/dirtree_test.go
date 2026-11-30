package operation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A directory read used to be a flat list of every entry, .git included, with
// nothing about what the entries are. The model then learned the shape it
// needed from a second bash find or ls, and on a repo root that find walked
// .git/objects. The tree answers what a directory read is for in one turn and
// hides the two trees that drown every listing they appear in.
func TestDirectoryReadIsAOneLevelTreeWithoutDotGit(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{".git/objects", "node_modules/leftpad", "harness/tool", "docs"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]time.Time{
		"main.go":   time.Now().Add(-48 * time.Hour),
		"README.md": time.Now().Add(-72 * time.Hour),
	}
	for name, at := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// AGENTS.md is the newest entry, written just now.
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := listDirectory(dir)
	if err != nil {
		t.Fatalf("listDirectory: %s", err)
	}
	// The header names what it hides, so the ban is on listing lines: a
	// trailing slash is what an entry line carries and the header does not.
	for _, banned := range []string{".git/", "node_modules/"} {
		if strings.Contains(out, banned) {
			t.Errorf("the tree still lists %s:\n%s", banned, out)
		}
	}
	if !strings.Contains(out, "harness/") || !strings.Contains(out, "docs/") {
		t.Errorf("subdirs are not shown with their trailing slash:\n%s", out)
	}
	if !strings.Contains(out, "descend another level") {
		t.Error("the tree does not say how to go deeper")
	}
	if !strings.Contains(out, "files (3, newest first):") {
		t.Errorf("the file section is wrong:\n%s", out)
	}
	if strings.Index(out, "AGENTS.md") > strings.Index(out, "main.go") {
		t.Errorf("files are not newest first:\n%s", out)
	}
	// main.go is code, not a doc or entry file, so it belongs to the files
	// section alone. The docs section carries the .md and entry files with
	// their ages.
	if !strings.Contains(out, "AGENTS.md (0m ago)") || !strings.Contains(out, "README.md (3d ago)") {
		t.Errorf("docs and entry files are missing their ages:\n%s", out)
	}
	if strings.Contains(out, "main.go (") {
		t.Errorf("a code file was dressed up as a doc:\n%s", out)
	}
	if strings.HasPrefix(out, "\n") || !strings.HasPrefix(out, "Directory ") {
		t.Errorf("the tree does not open by naming the directory:\n%s", out)
	}
}

// A missing or unreadable directory used to render as an empty result marked
// completed, the same silence that made inspect's failures invisible. The
// error now travels.
func TestDirectoryReadSurfacesTheError(t *testing.T) {
	if _, err := listDirectory(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a missing directory read reported success")
	}
}

// A big flat directory is the wall this shape exists to replace: the listing
// is capped and says how many it did not show.
func TestDirectoryReadCapsAFlatWallOfFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 100; i++ {
		name := filepath.Join(dir, "f"+string(rune('a'+i%26))+strings.Repeat("x", i/26)+".go")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := listDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "files (100, newest first):") {
		t.Errorf("the count does not name the whole set:\n%s", out)
	}
	if !strings.Contains(out, "... 40 more") {
		t.Errorf("the listing does not say what it cut:\n%s", out)
	}
}
