package pathguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveConfinesToRoots(t *testing.T) {
	root := filepath.Join(t.TempDir(), "proj")
	_ = os.MkdirAll(root, 0o755)
	inside := filepath.Join(root, "a.txt")
	if err := os.WriteFile(inside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve("a.txt", root); err != nil {
		t.Fatalf("inside refused: %v", err)
	}
	if _, err := Resolve("../../../../etc/passwd", root); err == nil {
		t.Fatal("traversal outside root allowed")
	}
	if _, err := Resolve("/etc/passwd", root); err == nil {
		t.Fatal("absolute outside root allowed")
	}
	// Symlink inside the root pointing out is judged by its target.
	outside := t.TempDir()
	secret := filepath.Join(outside, "s.txt")
	_ = os.WriteFile(secret, []byte("s"), 0o644)
	// TempDir is itself an allowed root, so point at a non-temp target.
	link := filepath.Join(root, "link")
	if err := os.Symlink("/etc", link); err == nil {
		if _, err := Resolve("link/passwd", root); err == nil {
			t.Fatal("symlink escape allowed")
		}
	}
}

func TestSensitiveDeniedEvenInRoot(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("K=v"), 0o600)
	if _, err := Resolve(".env", root); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf(".env not denied: %v", err)
	}
	home, _ := os.UserHomeDir()
	if !Sensitive(filepath.Join(home, ".ssh", "id_rsa")) {
		t.Fatal("ssh key not sensitive")
	}
	if !Sensitive("/proc/1/environ") {
		t.Fatal("proc environ not sensitive")
	}
}

func TestWithinRootsCwd(t *testing.T) {
	root := t.TempDir()
	if !WithinRoots(root, root) {
		t.Fatal("root cwd refused")
	}
	if WithinRoots("/etc", root) {
		t.Fatal("/etc cwd allowed")
	}
}
