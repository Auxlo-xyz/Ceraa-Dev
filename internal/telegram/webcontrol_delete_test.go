package telegram

import (
	"os"
	"path/filepath"
	"testing"
)

// The delete path must keep the editor's confinement: only files/ and
// workspace/ are reachable, the parent is resolved inside the root (so a
// symlinked directory cannot walk the delete outside it), and a symlink file
// is removed as a link without touching its target.
func TestWebDeleteFileStaysInsideTheRoots(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(files, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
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

	if err := webDeleteFile("files/ok.txt"); err != nil {
		t.Errorf("webDeleteFile(files/ok.txt) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(files, "ok.txt")); !os.IsNotExist(err) {
		t.Errorf("webDeleteFile left the file behind")
	}

	if err := webDeleteFile("files/link/secret.txt"); err == nil {
		t.Errorf("webDeleteFile walked through an escaping symlink")
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Errorf("the outside file was touched: %v", err)
	}

	if err := webDeleteFile("files/leak.txt"); err != nil {
		t.Errorf("webDeleteFile(files/leak.txt) = %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Errorf("deleting a symlink removed its target: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(files, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"config/ceraa/config.json", "files", "files/sub", "files/missing.txt"} {
		if err := webDeleteFile(rel); err == nil {
			t.Errorf("webDeleteFile(%q) succeeded, want refusal", rel)
		}
	}
}
