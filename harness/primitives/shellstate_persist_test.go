package primitives

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Shell state must survive the death of the process that built it: the
// persisted copy of the working directory and exported variables takes over
// when the in-memory map is empty, the shape of every daemon restart.
func TestShellStatePersistsAcrossARebuiltStore(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_SHELLSTATE_DIR", dir)
	key := "sess-persist-test"
	if _, err := RunShellState(context.Background(), "cd /tmp && export PERSISTVAR=hello", "/tmp", 10*time.Second, nil, key); err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	shellStateStore.Lock()
	delete(shellStateStore.m, key)
	shellStateStore.Unlock()
	res, err := RunShellState(context.Background(), "pwd && echo $PERSISTVAR", "/tmp", 10*time.Second, nil, key)
	if err != nil {
		t.Fatalf("post-restart call failed: %v", err)
	}
	if !strings.Contains(res.Content, "hello") {
		t.Fatalf("the exported variable did not survive the restart: %q", res.Content)
	}
	if !strings.Contains(res.Content, "/tmp") {
		t.Fatalf("the cwd did not survive the restart: %q", res.Content)
	}
}

// Without the directory set the in-memory behaviour is unchanged, and a
// hostile state key cannot write outside the directory.
func TestShellStatePathIsContained(t *testing.T) {
	t.Setenv("CERAA_SHELLSTATE_DIR", "/state-root")
	path, ok := shellStatePath("../../etc/passwd")
	if !ok {
		t.Fatal("persistence off despite the directory being set")
	}
	if strings.Contains(path, "..") || !strings.HasPrefix(path, "/state-root/shellstate/") {
		t.Fatalf("state path escaped the directory: %q", path)
	}
	t.Setenv("CERAA_SHELLSTATE_DIR", "")
	if _, ok := shellStatePath("k"); ok {
		t.Fatal("persistence on with no directory configured")
	}
}
