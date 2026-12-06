package telegram

import (
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ceraa/internal/paths"
)

// restartNoticeFile overrides the notice path in tests. Empty means the data
// directory, beside the config it already owns.
var restartNoticeFile string

// pprofAddrFile overrides the debug-address path in tests. Empty means the data
// directory, beside the config it already owns.
var pprofAddrFile string

func noticePath() string {
	if restartNoticeFile != "" {
		return restartNoticeFile
	}
	return filepath.Join(paths.DataDir(), "restart-notice")
}

// The back-online notice crosses the exec in a file, not the environment.
// os.Setenv and os.Unsetenv share one process-wide map with no lock, so a
// boot that read the environment while the notice goroutine cleared it died
// in a SIGSEGV inside Getenv. A file survives syscall.Exec just as well and
// touches no shared map.

// /restart shuts the bot down cleanly and starts it again as the same binary
// with the same arguments and environment.
//
// It is an exec rather than an exit because there is no supervisor. The daemon
// slot is a pid file, not a process manager, so a plain exit would leave the
// bot down until an operator came back. syscall.Exec replaces the process
// image in place: the pid file defer in Run removes the old claim, the new
// image re-claims it, and the pid does not even change.
//
// Owner-only by construction. The poll loop rejects any sender who is not the
// allowed user before any command runs, so no second check lives here. A
// restart from a stranger would be a remote shutdown button, which is why the
// gate order matters more than the handler.

var restartState struct {
	sync.Mutex
	armed  bool
	chatID int64
}

// handleRestart tells the chat what is happening, arms the restart, and then
// stops the process through the same signal path a SIGTERM takes. Going
// through stopSignals matters: the poll loop, the watchers and the deferred
// cleanup in Run all key off the shutdown context, so every close hook runs
// before cmd/root.go execs the new image. The stop runs on a short delay so
// the confirmation send above has left the building first.
func handleRestart(token string, chatID int64) {
	send(token, chatID, "Restarting Ceraa. Back in a moment.")
	armRestart(chatID)
	go func() {
		time.Sleep(2 * time.Second)
		stopSignals()
	}()
}

// armRestart records a restart request. Split from handleRestart so tests can
// drive the flag without touching the network or the signal context.
func armRestart(chatID int64) {
	restartState.Lock()
	defer restartState.Unlock()
	restartState.armed = true
	restartState.chatID = chatID
	// Written here rather than at exec time so nothing between Run returning
	// and the exec can lose it. The boot side consumes and deletes it. Best
	// effort: a restart that cannot leave a notice is still a restart.
	writeRestartNotice(chatID)
}

// writeRestartNotice records the chat atomically: temp file plus rename, so a
// crash mid-write leaves the previous state rather than a torn number.
func writeRestartNotice(chatID int64) {
	path := noticePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restart-notice-*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.WriteString(strconv.FormatInt(chatID, 10)); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	_ = os.Rename(name, path)
}

// RestartRequested reports whether the last Run ended by restart. cmd/root.go
// checks it after Run returns and execs the new image when it is set.
func RestartRequested() bool {
	restartState.Lock()
	defer restartState.Unlock()
	return restartState.armed
}

// takeRestartNotice consumes the pending back-online notice, if any. Called
// once, at boot, after the bot token is known.
func takeRestartNotice() (int64, bool) {
	raw, err := os.ReadFile(noticePath())
	if err != nil {
		return 0, false
	}
	// Consumed even when garbage: a notice that survives would greet the chat
	// again on every later boot.
	_ = os.Remove(noticePath())
	chatID, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || chatID == 0 {
		return 0, false
	}
	return chatID, true
}

// sendRestartNotice reports back-online to the chat that asked for the
// restart. Best effort: a restart that cannot reach Telegram is still a
// restart, and must not fail the boot.
//
// The tip is the point. A restart mints a new quick-tunnel hostname and the
// server republishes the button within seconds, but Telegram caches that button
// per client and no API call evicts it, so the phone can keep opening the dead
// address for a couple of minutes. Without the tip the only visible symptom is
// a 1033 on a tap that looks like it should work, which reads as the bot being
// broken rather than as a button that has not caught up yet.
func sendRestartNotice(token string) {
	chatID, ok := takeRestartNotice()
	if !ok {
		return
	}
	send(token, chatID, "Back online. Restart complete.\n\nTip: Web takes about extra ~2 minutes to refresh, please wait.")
}

// restartShutdown stops the process the way a SIGTERM would. A variable
// rather than a direct call so tests can observe the signal path without
// cancelling the shared shutdown context the whole package reads.
var restartShutdown = func() { stopSignals() }

var restartWatchOnce sync.Once

// WatchRestartSignal arms the same self-exec restart when the process
// receives SIGUSR1. This is the CLI half: `ceraa restart` signals the running
// daemon instead of stopping and starting it, so both surfaces funnel into
// one shutdown path and one exec. SIGUSR1 rather than SIGHUP because a
// hangup must never reboot the bot; USR1 carries no such baggage.
func WatchRestartSignal() {
	restartWatchOnce.Do(func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGUSR1)
		go func() {
			for range sig {
				// Chat zero means no Telegram notice: the CLI reports the
				// outcome itself, and takeRestartNotice rejects zero anyway.
				armRestart(0)
				restartShutdown()
			}
		}()
	})
}

// ExecSelf replaces the running process with a fresh instance of the same
// binary, arguments and environment. It returns only when the exec itself
// fails, in which case the caller reports the error and the process exits
// without restarting.
func ExecSelf() error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(bin, os.Args, execEnv())
}

// execEnv is the environment for the next image: this process's own, plus an
// optional pprof address read from pprof-addr in the data directory.
//
// The file exists because a restart is an exec, and an exec reuses the current
// environment: there is no way to add a variable to a running process from
// outside. A file survives the exec and is read here, so an operator can turn
// the loopback profiler on for the next image without stopping the daemon. A
// CERAA_PPROF_ADDR already in the environment wins, so an explicit value is
// never overridden.
func execEnv() []string {
	env := os.Environ()
	if os.Getenv("CERAA_PPROF_ADDR") != "" {
		return env
	}
	raw, err := os.ReadFile(debugAddrPath())
	if err != nil {
		return env
	}
	addr := strings.TrimSpace(string(raw))
	if addr == "" {
		return env
	}
	// A duplicate key is ambiguous (os.Getenv takes the first), so drop any
	// existing entry, including an empty one, before appending the address.
	out := env[:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, "CERAA_PPROF_ADDR=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "CERAA_PPROF_ADDR="+addr)
}

// debugAddrPath is where execEnv looks for the pprof address.
func debugAddrPath() string {
	if pprofAddrFile != "" {
		return pprofAddrFile
	}
	return filepath.Join(paths.DataDir(), "pprof-addr")
}
