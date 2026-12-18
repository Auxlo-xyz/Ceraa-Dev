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

// Dotfiles are hidden from the listing, and hidden must mean unreachable:
// a direct path, a dot directory, a write, a delete and a symlink alias
// onto a dotfile are all refused.
func TestWebFileEditorRefusesDotfiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	files := filepath.Join(dir, "files")
	t.Setenv("CERAA_FILES_DIR", files)
	t.Setenv("CERAA_WORKSPACE_ROOT", filepath.Join(dir, "workspace"))
	for _, d := range []string{files, filepath.Join(dir, "workspace"), filepath.Join(files, ".hidden")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(files, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, ".hidden", "inner.txt"), []byte("inner"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(files, ".env"), filepath.Join(files, "alias.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if got, err := webReadFile("files/.env"); err == nil {
		t.Errorf("webReadFile read a dotfile by direct path: %q", got)
	}
	if got, err := webReadFile("files/.hidden/inner.txt"); err == nil {
		t.Errorf("webReadFile read inside a dot directory: %q", got)
	}
	if got, err := webReadFile("files/alias.txt"); err == nil {
		t.Errorf("webReadFile followed a symlink onto a dotfile: %q", got)
	}
	if _, err := webFiles("files/.hidden"); err == nil {
		t.Errorf("webFiles listed a dot directory by direct path")
	}
	if err := webWriteFile("files/.env", "SECRET=2"); err == nil {
		t.Errorf("webWriteFile wrote a dotfile")
	}
	if err := webWriteFile("files/.newdir/x.txt", "x"); err == nil {
		t.Errorf("webWriteFile created a dot directory")
	}
	if err := webDeleteFile("files/.env"); err == nil {
		t.Errorf("webDeleteFile deleted a dotfile")
	}
	if raw, err := os.ReadFile(filepath.Join(files, ".env")); err != nil || string(raw) != "SECRET=1" {
		t.Errorf("dotfile changed under refused operations: %q, %v", raw, err)
	}
	// Ordinary files keep working, and the listing still hides dotfiles.
	if got, err := webReadFile("files/ok.txt"); err != nil || got != "ok" {
		t.Errorf("webReadFile(files/ok.txt) = (%q, %v), want (ok, nil)", got, err)
	}
	entries, err := webFiles("files")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name == ".env" || entry.Name == ".hidden" || entry.Name == "alias.txt" {
			t.Errorf("listing shows %q", entry.Name)
		}
	}
}
