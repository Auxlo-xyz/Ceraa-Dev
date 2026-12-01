package primitives

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// December bug #5 (Trey, 2026-12-01 ~10:35 WAT): bash errors drift when the
// container resets under a session. Exit 137 (msg[552]) was a bare code when
// the cgroup OOM killer took a batch job down; exit 127 (msg[12, 18, 20])
// hid a venv python3 symlink pointing into the old container's /usr/bin;
// and a restored cwd pointing outside the fresh container made the wrapper's
// cd fail silently, drifting every relative path after it.
func TestExit137ExplainsTheKill(t *testing.T) {
	msg := explainExit("exit status 137", "", nil, "python3 /tmp/test_declick_fast.py", "")
	if !strings.Contains(msg, "SIGKILL") || !strings.Contains(msg, "out of memory") {
		t.Fatalf("exit 137 was not decoded as a kill: %q", msg)
	}
}

func TestRunShellSurfacesExit137(t *testing.T) {
	res, err := RunShell("exit 137", "", 10*time.Second)
	if err == nil {
		t.Fatal("expected an error from exit 137")
	}
	if !strings.Contains(res.Error, "SIGKILL") {
		t.Fatalf("exit 137 was not decoded end to end: %q", res.Error)
	}
}

func TestExit127NamesABrokenSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("/nonexistent-python3-target", filepath.Join(dir, "python3")); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + dir + ":/usr/bin:/bin"}
	msg := explainExit("exit status 127", "bash: python3: command not found", env, "python3 /tmp/test_declick.py", "")
	if !strings.Contains(msg, "broken symlink") || !strings.Contains(msg, filepath.Join(dir, "python3")) || !strings.Contains(msg, "/nonexistent-python3-target") {
		t.Fatalf("exit 127 did not name the broken symlink: %q", msg)
	}
}

// The venv case rides the shell state, not the child env: the previous
// session exported its PATH delta inside the wrapper, so the drift check
// has to search that PATH too.
func TestExit127FindsBrokenSymlinkViaStateDelta(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("/nonexistent-python3-target", filepath.Join(dir, "python3")); err != nil {
		t.Fatal(err)
	}
	delta := `declare -x PATH="` + dir + `:/usr/bin:/bin"`
	msg := explainExit("exit status 127", "bash: python3: command not found", nil, "python3 -V", stateDeltaPath(&shellState{delta: []string{delta}}))
	if !strings.Contains(msg, "broken symlink") || !strings.Contains(msg, filepath.Join(dir, "python3")) {
		t.Fatalf("the state-replayed PATH was not searched: %q", msg)
	}
}

func TestExit127StaysPlainWhenNothingIsBroken(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ls"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + dir + ":/usr/bin:/bin"}
	msg := explainExit("exit status 127", "bash: nope: command not found", env, "nope --version", "")
	if strings.Contains(msg, " - process killed") || strings.Contains(msg, "broken symlink") {
		t.Fatalf("a plain not-found grew hints it did not earn: %q", msg)
	}
}

// A restored cwd pointing outside the fresh container used to make the
// wrapper's cd fail silently into `|| true`, so the command ran in the
// daemon's own directory and every relative path drifted. The load resets
// to the caller's workDir and says so, and the corrected cwd takes over.
func TestShellStateCwdResetWhenPreviousCwdIsGone(t *testing.T) {
	key := "sess-cwd-reset-test"
	shellStateStore.Lock()
	shellStateStore.m[key] = &shellState{cwd: "/nonexistent-cwd-xyz"}
	shellStateStore.Unlock()
	defer func() {
		shellStateStore.Lock()
		delete(shellStateStore.m, key)
		shellStateStore.Unlock()
	}()
	workDir := t.TempDir()
	res, err := RunShellState(context.Background(), "pwd", workDir, 10*time.Second, nil, key)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if !strings.Contains(res.Content, "[shell state reset: previous cwd missing]") {
		t.Fatalf("the reset was silent: %q", res.Content)
	}
	if !strings.Contains(res.Content, workDir) {
		t.Fatalf("the command did not run in workDir after the reset: %q", res.Content)
	}
	res2, err := RunShellState(context.Background(), "pwd", workDir, 10*time.Second, nil, key)
	if err != nil {
		t.Fatalf("follow-up failed: %v", err)
	}
	if strings.Contains(res2.Content, "[shell state reset") {
		t.Fatalf("a healthy cwd still reported a reset: %q", res2.Content)
	}
	if !strings.Contains(res2.Content, workDir) {
		t.Fatalf("the follow-up did not stay in workDir: %q", res2.Content)
	}
}
