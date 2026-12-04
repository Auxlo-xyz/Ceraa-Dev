package miniapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ceraa/internal/envs"
	"ceraa/internal/paths"
	"ceraa/internal/provision"
)

// tunnelStartup is how long the client is given to announce an origin.
//
// A quick tunnel normally announces in a handful of seconds. The bound exists
// so a client that is installed but cannot reach the edge refuses instead of
// leaving a chat message unanswered forever, and it is generous rather than
// tight because a cold handshake on a slow link is the common case here, not a
// failure. Nothing waits on it during shutdown: the start hangs off the
// server's own context, so closing the surface ends the handshake at once.
const tunnelStartup = 45 * time.Second

// tunnelTail bounds what a failure puts in the log. The client's whole output
// is a wall of lines with a run id in every one; the last few are what a
// person can actually act on, and they are the ones that say why it stopped.
const tunnelTail = 4

// tunnelDrain is how long the client's pipes are given after it is stopped,
// before they are closed regardless of who still holds them.
//
// Zero here is a shutdown that does not finish. Our stdout and stderr are a
// sink rather than an *os.File, so os/exec gives each one a pipe and a
// goroutine copying out of it, and Wait does not return until those goroutines
// end. Cancelling the context kills the client we started and nothing else, so
// any child it forked is reparented to init and keeps the write end of that
// pipe open - and a shell that forks rather than execs is the ordinary case,
// not an exotic one. Close then waits on done, which waits on Wait, which waits
// on a process we no longer own and cannot signal.
//
// The grace is short because there is nothing to wait for. Whatever the client
// had buffered is already in the sink by the time it is killed, and the tail is
// only read on the failure paths, where being a few lines late costs nothing.
const tunnelDrain = 500 * time.Millisecond

// TunnelEnabled reports whether the public front was asked for at startup.
//
// It stays a separate switch from Enabled because opening a loopback port and
// putting that port on the internet are different decisions, and only one of
// them publishes the surface. It is on by default for the same reason Enabled is:
// the common case is a single operator who wants the interface, and a silent
// failure that looks like a broken feature costs more than an unexpected tunnel.
func TunnelEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Get("MINIAPP_TUNNEL"))) {
	case "0", "false", "no", "off", "none", "disabled":
		return false
	default:
		return true
	}
}

// tunnelCommand resolves the client that will carry the address, provisioning
// one when this machine has none.
//
// The override wins over provisioning, because an operator who named a binary
// has made a decision and a download that ignores it contradicts them. It is
// also how a test points the seam at a script instead of the real client.
//
// The second result is what provisioning did, empty when it did nothing worth
// saying. It is a path and a log line rather than an error, because the absence
// of a client is carried by the empty path and explained by that same line.
func tunnelCommand() (string, string) {
	if name := strings.TrimSpace(envs.Get("CLOUDFLARED")); name != "" {
		return name, ""
	}
	return provision.EnsureCloudflared()
}

// resolveTunnelClient is the seam between StartTunnel and provisioning: the
// real one fetches a client, and a test supplies an answer without downloading
// tens of megabytes to learn that a path is empty.
var resolveTunnelClient = tunnelCommand

// quickTunnelSuffix is the domain a quick tunnel is published under. It is
// part of the contract rather than a shortcut: a quick tunnel is the only mode
// this ever runs, and an address on any other domain is not an address we
// asked for.
const quickTunnelSuffix = ".trycloudflare.com"

// tunnelOriginFrom pulls the origin out of one line of the client's output.
//
// The acceptance test is the domain, not merely the presence of an https link,
// because the first thing the client prints is a terms banner carrying two
// links of its own. Taking the first https anywhere in the output advertised
// cloudflare.com's terms page as the surface's address, in 222ms and long
// before any tunnel existed, and the page that came back was theirs rather
// than ours.
//
// The announcement is printed inside a drawn box, so the line carries a border
// and a run of padding after the address; cutting at the first delimiter
// handles that, and every candidate on the line is tested rather than only the
// first.
func tunnelOriginFrom(line string) string {
	const marker = "https://"
	for _, part := range strings.Split(line, marker)[1:] {
		end := strings.IndexAny(part, " \t\"'`),;|")
		if end == 0 {
			continue
		}
		if end < 0 {
			end = len(part)
		}
		host := hostOf(marker + part[:end])
		if len(host) <= len(quickTunnelSuffix) {
			continue
		}
		if !strings.EqualFold(host[len(host)-len(quickTunnelSuffix):], quickTunnelSuffix) {
			continue
		}
		// The host and not the candidate, because a line the client logs once
		// it is serving carries the address with a path on the end of it.
		return marker + host
	}
	return ""
}

// hostOf reduces an address to its host, dropping any path it carries and a
// trailing dot a resolver would treat as the same name.
func hostOf(origin string) string {
	host := strings.TrimPrefix(origin, "https://")
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	return strings.TrimSuffix(host, ".")
}

// lineSink turns the child's two streams into lines.
//
// Both point at one sink on purpose: which of them carries the announcement is
// a detail of the client's version, and guessing wrong means waiting for an
// address that arrived on the stream nobody is reading. The two copying
// goroutines are serialised against each other, so a line is never torn in
// half by a write arriving from the other stream.
type lineSink struct {
	mu   sync.Mutex
	buf  []byte
	tail []string
	line func(string)
}

func (s *lineSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		text := strings.TrimRight(string(s.buf[:i]), "\r")
		s.buf = s.buf[i+1:]
		s.tail = append(s.tail, text)
		if len(s.tail) > tunnelTail {
			s.tail = s.tail[len(s.tail)-tunnelTail:]
		}
		if s.line != nil {
			s.line(text)
		}
	}
	return len(p), nil
}

// report is the handful of lines a failure carries, not the whole log.
func (s *lineSink) report() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.tail, " | ")
}

// lastError is the final line the client wrote, which is normally the one
// that says why it stopped.
func (s *lineSink) lastError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.tail) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(s.tail[i]); line != "" {
			return line
		}
	}
	return ""
}

// tunnelFailure names what went wrong and carries the client's own last words,
// which are the part a person can act on.
func tunnelFailure(reason string, sink *lineSink) error {
	if last := sink.lastError(); last != "" {
		return fmt.Errorf("%s: %s", reason, last)
	}
	return errors.New(reason)
}

// tunnelLogPath is where the client's stderr is kept between restarts.
func tunnelLogPath() string {
	return filepath.Join(paths.DataDir(), "logs", "tunnel.log")
}

// openTunnelLog appends to the tunnel log. A log that cannot be opened is not a
// reason to refuse a tunnel, so a failure returns nil and the client's output
// stays on the sink alone.
func openTunnelLog() *os.File {
	path := tunnelLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	return file
}

// Tunnel is one running client and the origin it announced.
type Tunnel struct {
	origin string
	cancel context.CancelFunc
	done   chan struct{}
}

// Origin is where the surface is reachable from outside this machine.
func (t *Tunnel) Origin() string { return t.origin }

// Gone reports whether the client has exited.
//
// The origin is a hostname the other end chose, and nothing on this side makes it
// stop resolving: the address keeps reading back perfectly well after the process
// that was serving it is gone. A caller that trusts Origin alone therefore
// advertises a dead address forever, which is how a menu button ends up pointing
// at something that answers Cloudflare's 1033.
func (t *Tunnel) Gone() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

// Close ends the client and waits for the child to be gone, so a shutdown
// never leaves a process holding an origin nobody is watching any more.
func (t *Tunnel) Close() {
	t.cancel()
	<-t.done
}

// reapStaleTunnels kills tunnel clients an earlier life of this daemon left
// behind, before a fresh one is spawned.
//
// A quick tunnel is one process among the daemon's children, and it outlives
// its parent: a daemon that dies by signal, by panic, or under the OOM killer
// leaves the client running, fronting an origin whose announcement went with
// the daemon that read it. Nothing references that origin any more, because
// the next boot mints a new address and points the button at it, so the
// leftover is pure leak: a live process holding a connection for a URL nobody
// will load again, and the box collects one per crash.
//
// The match is on the client's own command line rather than its name, so an
// override client is cleaned up too: a "--url" argument whose value is this
// surface's address, in the bare or http form the spawn and the client's own
// logging use, describes exactly one thing, the tunnel for this port. A
// zombie is skipped: it is already dead and a signal to it does nothing.
func reapStaleTunnels(address string) {
	self := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		for i, arg := range args {
			if arg != "--url" || i+1 >= len(args) {
				continue
			}
			next := args[i+1]
			if next != address && next != "http://"+address {
				break
			}
			_ = syscall.Kill(pid, syscall.SIGTERM)
			time.Sleep(300 * time.Millisecond)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			break
		}
	}
}

// startTunnel runs the client against address and returns once it has said
// where it put it.
//
// The wait is the whole point. The origin is handed out by the other end and
// is not known here until it prints, so answering before the announcement
// would mean handing out a guess. base cancels a handshake that is still in
// flight, which is how shutdown avoids waiting out tunnelStartup.
func startTunnel(base context.Context, command, address string) (*Tunnel, error) {
	// Defensive: the reason a client is missing is carried by the caller that
	// resolved it, and reaching here without one means that contract broke.
	if command == "" {
		return nil, errors.New("no tunnel client to run")
	}
	if base == nil {
		base = context.Background()
	}
	reapStaleTunnels(address)
	ctx, cancel := context.WithCancel(base)
	cmd := exec.CommandContext(ctx, command, "tunnel", "--url", address, "--no-autoupdate")
	// Without this, Wait blocks on a pipe a child of the client is still
	// holding, and Close blocks on Wait. See tunnelDrain.
	cmd.WaitDelay = tunnelDrain

	sink := &lineSink{}
	found := make(chan string, 1)
	sink.line = func(text string) {
		origin := tunnelOriginFrom(text)
		if origin == "" {
			return
		}
		// The first announcement wins. The client repeats the address in the
		// request log later, with a path on the end of it, and taking that one
		// would report a URL that a browser cannot open.
		select {
		case found <- origin:
		default:
		}
	}
	logFile := openTunnelLog()
	cmd.Stdout = sink
	if logFile != nil {
		cmd.Stderr = io.MultiWriter(sink, logFile)
	} else {
		cmd.Stderr = sink
	}

	if err := cmd.Start(); err != nil {
		cancel()
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("start %s: %w", command, err)
	}
	// Started, so the child has to be reaped whether or not this wait
	// succeeds. Leaving it unreaped is how a tunnel outlives the surface that
	// asked for it.
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		if logFile != nil {
			_ = logFile.Close()
		}
		close(done)
	}()

	timer := time.NewTimer(tunnelStartup)
	defer timer.Stop()
	select {
	case origin := <-found:
		return &Tunnel{origin: origin, cancel: cancel, done: done}, nil
	case <-ctx.Done():
		cancel()
		<-done
		return nil, errors.New("the surface closed before the tunnel announced an address")
	case <-done:
		cancel()
		reportTunnel(sink)
		return nil, tunnelFailure("the tunnel client exited before announcing an address", sink)
	case <-timer.C:
		cancel()
		<-done
		reportTunnel(sink)
		return nil, tunnelFailure("the tunnel client announced no address in time", sink)
	}
}

// reportTunnel puts what the client actually said into the log. The answer a
// caller is handed stays to one sentence; the lines behind it are the ones
// that explain it, and they belong somewhere with room for them.
func reportTunnel(sink *lineSink) {
	if tail := sink.report(); tail != "" {
		warn("Mini App tunnel client said: " + tail)
	}
}

const (
	// tunnelAttempts, tunnelRetryBudget and tunnelRetryBase shape the retry of
	// a start: five tries, a doubling pause between them, and no new try once
	// the budget is spent. A refusal at the far end is usually transient, and a
	// single attempt turned it into "could not start" for the user.
	tunnelAttempts    = 5
	tunnelRetryBudget = 2 * time.Minute
	tunnelRetryBase   = 2 * time.Second
)

// TunnelStartWindow is the longest a StartTunnel call can take: the retry
// budget plus one handshake. Callers that time it out use this rather than
// their own guess.
const TunnelStartWindow = tunnelRetryBudget + tunnelStartup

// retryTunnel runs start until it succeeds, the attempts run out, or the
// budget does.
func retryTunnel(ctx context.Context, start func() (*Tunnel, error)) (*Tunnel, error) {
	return retryTunnelWithin(ctx, start, tunnelAttempts, tunnelRetryBudget, tunnelRetryBase)
}

// retryTunnelWithin is retryTunnel with the limits as parameters, so a test can
// run it without waiting out the real pauses.
func retryTunnelWithin(ctx context.Context, start func() (*Tunnel, error), attempts int, budget, base time.Duration) (*Tunnel, error) {
	started := time.Now()
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			pause := base << (attempt - 2)
			if time.Since(started)+pause > budget {
				break
			}
			select {
			case <-time.After(pause):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		tunnel, err := start()
		if err == nil {
			return tunnel, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Since(started) >= budget {
			break
		}
		warn(fmt.Sprintf("Mini App tunnel attempt %d/%d failed: %s", attempt, attempts, err.Error()))
	}
	return nil, lastErr
}
