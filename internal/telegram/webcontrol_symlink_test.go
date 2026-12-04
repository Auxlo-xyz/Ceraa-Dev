package telegram

import (
	"os"
	"path/filepath"
	"testing"
)

// The path-string confinement in webFileRoot is bypassed by symlinks: a link
// inside files/ can name anything outside it, and os.Stat/os.ReadFile follow
// it. The listing, the read and the write must all resolve the real path and
// refuse anything outside the resolved root.
func TestWebFileEditorRefusesSymlinkEscapes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	files := filepath.Join(dir, "files")
	outside := filepath.Join(dir, "outside")
	t.Setenv("CERAA_FILES_DIR", files)
	t.Setenv("CERAA_WORKSPACE_ROOT", filepath.Join(dir, "workspace"))
	for _, d := range []string{files, outside, filepath.Join(dir, "workspace")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(files, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(files, "leak.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := webFiles("files/link"); err == nil {
		t.Errorf("webFiles listed a directory reached through an escaping symlink")
	}
	if got, err := webReadFile("files/link/secret.txt"); err == nil {
		t.Errorf("webReadFile read outside the root through a symlink: %q", got)
	}
	if got, err := webReadFile("files/leak.txt"); err == nil {
		t.Errorf("webReadFile followed a symlink file outside the root: %q", got)
	}
	if err := webWriteFile("files/link/planted.txt", "pwned"); err == nil {
		t.Errorf("webWriteFile wrote outside the root through a symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "planted.txt")); err == nil {
		t.Errorf("webWriteFile created a file outside the root")
	}

	// A symlink that stays inside the root is not an escape and must not make
	// the whole editor unusable.
	inside := filepath.Join(files, "inside")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inside, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, filepath.Join(files, "alias")); err != nil {
		t.Fatal(err)
	}
	if got, err := webReadFile("files/alias/ok.txt"); err != nil || got != "ok" {
		t.Errorf("webReadFile(files/alias/ok.txt) = (%q, %v), want (ok, nil)", got, err)
	}
}
