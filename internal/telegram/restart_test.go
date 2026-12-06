package telegram

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ceraa/internal/telegram/menus"
)

// isolateRestartNotice points the back-online notice at a temp file: the
// notice crosses the exec in the data directory, and a test must neither read
// the live install's notice nor leave one behind for the next boot.
func isolateRestartNotice(t *testing.T) {
	t.Helper()
	previous := restartNoticeFile
	restartNoticeFile = filepath.Join(t.TempDir(), "restart-notice")
	t.Cleanup(func() { restartNoticeFile = previous })
}

// /restart must appear in the menu and help catalog, because that catalog is
// what setMyCommands and /help render from. A handler without a catalog entry
// is a command nobody can discover.
func TestRestartCommandListed(t *testing.T) {
	for _, spec := range menus.Commands() {
		if spec.Command == "restart" {
			return
		}
	}
	t.Error("restart missing from the command catalog")
}

// The arm/report path is the whole restart decision as far as cmd/root.go is
// concerned, so it is pinned without touching the network or signals.
func TestRestartArmsAndReports(t *testing.T) {
	t.Cleanup(func() {
		restartState.Lock()
		restartState.armed = false
		restartState.chatID = 0
		restartState.Unlock()
	})
	isolateRestartNotice(t)
	if RestartRequested() {
		t.Fatal("restart reported as requested before anything armed it")
	}
	armRestart(12345)
	if !RestartRequested() {
		t.Error("restart not reported after arming")
	}
	restartState.Lock()
	chatID := restartState.chatID
	restartState.Unlock()
	if chatID != 12345 {
		t.Errorf("restart chat = %d, want 12345", chatID)
	}
}

// The back-online notice crosses the exec through the environment, and the
// boot side must consume it exactly once: a notice that survives would greet
// the chat again on every later boot.
func TestRestartNoticeRoundTrip(t *testing.T) {
	isolateRestartNotice(t)
	armRestart(67890)
	chatID, ok := takeRestartNotice()
	if !ok || chatID != 67890 {
		t.Fatalf("notice = (%d, %v), want (67890, true)", chatID, ok)
	}
	if _, ok := takeRestartNotice(); ok {
		t.Error("notice survived a take; it would repeat on the next boot")
	}
}

func TestRestartNoticeRejectsGarbage(t *testing.T) {
	isolateRestartNotice(t)
	for _, raw := range []string{"", "not-a-number", "0"} {
		if err := os.WriteFile(noticePath(), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := takeRestartNotice(); ok {
			t.Errorf("notice %q accepted, want rejection", raw)
		}
	}
}

// The CLI restart signals the process rather than stopping and starting it,
// so the signal must funnel into the same armed flag cmd/root.go execs on.
// The shutdown itself is stubbed: cancelling the shared context here would
// leak into every other test in the package.
func TestRestartSignalArmsRestart(t *testing.T) {
	t.Cleanup(func() {
		restartState.Lock()
		restartState.armed = false
		restartState.chatID = 0
		restartState.Unlock()
		restartShutdown = func() { stopSignals() }
	})
	isolateRestartNotice(t)
	var stopped atomic.Bool
	restartShutdown = func() { stopped.Store(true) }
	WatchRestartSignal()
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatalf("signal self: %s", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for (!RestartRequested() || !stopped.Load()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !RestartRequested() {
		t.Fatal("SIGUSR1 did not arm the restart")
	}
	if !stopped.Load() {
		t.Error("SIGUSR1 armed the restart but did not stop the process")
	}
}

// isolateDebugAddr points the exec-time pprof address at a temp file, for the
// same reason isolateRestartNotice does: a test must not read the live
// install's file nor leave one behind for the next restart.
func isolateDebugAddr(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pprof-addr")
	previous := pprofAddrFile
	pprofAddrFile = path
	t.Cleanup(func() { pprofAddrFile = previous })
	return path
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, key+"="); ok {
			return value
		}
	}
	return ""
}

// The debug address crosses the exec in a file because an exec cannot change
// the environment of the process it replaces; see ExecSelf.
func TestExecEnvReadsTheDebugAddressFromItsFile(t *testing.T) {
	path := isolateDebugAddr(t)
	if err := os.WriteFile(path, []byte("127.0.0.1:6060\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERAA_PPROF_ADDR", "")

	if got := envValue(execEnv(), "CERAA_PPROF_ADDR"); got != "127.0.0.1:6060" {
		t.Fatalf("CERAA_PPROF_ADDR = %q, want the trimmed file contents", got)
	}
}

func TestExecEnvKeepsAnExplicitDebugAddress(t *testing.T) {
	path := isolateDebugAddr(t)
	if err := os.WriteFile(path, []byte("127.0.0.1:6060"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERAA_PPROF_ADDR", "127.0.0.1:7070")

	if got := envValue(execEnv(), "CERAA_PPROF_ADDR"); got != "127.0.0.1:7070" {
		t.Fatalf("CERAA_PPROF_ADDR = %q, want the operator's value to win", got)
	}
}

func TestExecEnvWithoutAFileAddsNothing(t *testing.T) {
	isolateDebugAddr(t)
	t.Setenv("CERAA_PPROF_ADDR", "")

	if got := envValue(execEnv(), "CERAA_PPROF_ADDR"); got != "" {
		t.Fatalf("CERAA_PPROF_ADDR = %q, want none", got)
	}
}
