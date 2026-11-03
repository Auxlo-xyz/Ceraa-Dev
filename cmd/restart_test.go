package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"syscall"

	"ceraa/internal/procfile"
)

// The CLI restart waits on the pid file, not the process: the old image
// removes it in its shutdown defer and the new image rewrites it on claim,
// so a newer file is the restart completing. A file that never gets newer is
// a restart that never came back.
func TestWaitForPidRewriteSeesTheNewClaim(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa.pid")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	since := before.ModTime()
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.Remove(path)
		time.Sleep(100 * time.Millisecond)
		os.WriteFile(path, []byte("new"), 0o644)
	}()
	if err := waitForPidRewrite(path, since, 5*time.Second); err != nil {
		t.Errorf("wait missed the rewrite: %s", err)
	}
}

func TestWaitForPidRewriteTimesOut(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa.pid")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitForPidRewrite(path, before.ModTime(), 300*time.Millisecond); err == nil {
		t.Error("wait reported a restart nobody performed")
	}
}

// Restart must resolve as a subcommand, or `ceraa restart` falls through to
// the model as a prompt and spends an inference call on a one-word slip.
func TestRestartSubcommandRegistered(t *testing.T) {
	registerSubcommands()
	for _, sub := range root.Commands() {
		if sub.Name() == "restart" {
			return
		}
	}
	t.Error("restart not registered as a subcommand")
}

// A start while a daemon holds the slot must restart it, not refuse: the
// operator's intent is a fresh boot, and a refusal that looks like nothing
// happening reads as the command being broken.
func TestStartWhileRunningRestarts(t *testing.T) {
	registerSubcommands()
	origLive, origRestart := liveDaemon, restartRunning
	t.Cleanup(func() { liveDaemon, restartRunning = origLive, origRestart })
	liveDaemon = func() (procfile.Record, bool, error) { return procfile.Record{PID: 4321}, true, nil }
	called := false
	restartRunning = func() error { called = true; return nil }
	if err := startCmd.RunE(startCmd, nil); err != nil {
		t.Fatalf("start while running: %v", err)
	}
	if !called {
		t.Error("start while running did not restart the running daemon")
	}
}

func TestLiveDaemonPathSeesALiveDaemon(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa.pid")
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ticks, err := procfile.StartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	rec := procfile.Record{PID: cmd.Process.Pid, PGID: syscall.Getpgrp(), StartTicks: ticks, Command: "ceraa start"}
	if err := procfile.Write(path, rec); err != nil {
		t.Fatal(err)
	}
	if _, running, err := liveDaemonPath(path); err != nil || !running {
		t.Fatalf("live daemon not seen: running=%v err=%v", running, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("live record was removed")
	}
}

func TestLiveDaemonPathClearsStaleRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ceraa.pid")
	if err := os.WriteFile(path, []byte(`{"pid":3999999,"pgid":3999999,"start_ticks":1,"command":"ceraa start"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, running, err := liveDaemonPath(path)
	if err != nil {
		t.Fatalf("stale record: %v", err)
	}
	if running {
		t.Error("a dead pid was reported as a live daemon")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("stale record was not cleared")
	}
}
