package miniapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/internal/envs"
	"ceraa/internal/paths"
	"ceraa/internal/provision"
)

// tunnelStartup is how long one route add is given to finish.
//
// The first run creates the tunnel identity and waits for a certificate, and
// that wait can take minutes, so the bound is generous rather than tight: a
// tight bound would fail exactly the first boot it exists to serve. Later
// runs reuse the identity and answer in seconds. Nothing waits on it during
// shutdown: the start hangs off the server's own context, so closing the
// surface ends the wait at once.
const tunnelStartup = 5 * time.Minute

// tunnelCommandTimeout bounds the short commands, status and down. They talk
// to a local background service, so seconds are already generous; the bound
// exists so a wedged client cannot wedge the watchdog or shutdown with it.
const tunnelCommandTimeout = 15 * time.Second

// tunnelProfile is the opentunnel profile Ceraa owns. One profile, one route
// named miniapp, one stable origin: the identity behind it persists in the
// isolated state directory below, so the address survives restarts, purges
// and client replacements.
const tunnelProfile = "ceraa"

// tunnelRouteName is the subdomain label the Mini App is published under:
// https://miniapp.<id>.opentunnel.xyz.
const tunnelRouteName = "miniapp"

// tunnelTail bounds what a failure puts in the log. The client's whole output
// is more than a person can act on; the last few lines are the ones that say
// why it stopped.
const tunnelTail = 4

// tunnelDrain is how long the client's pipes are given after it is stopped,
// before they are closed regardless of who still holds them. Our stdout and
// stderr are a sink rather than an *os.File, so os/exec gives each one a pipe
// and a copying goroutine, and Run does not return until those goroutines
// end; a child the client forked could otherwise hold the wait open past the
// point where the client itself is gone.
const tunnelDrain = 500 * time.Millisecond

// TunnelEnabled reports whether the public front was asked for at startup.
//
// It stays a separate switch from Enabled because opening a loopback port and
// putting that port on the internet are different decisions, and only one of
// them publishes the surface. It is on by default for the same reason Enabled
// is: the common case is a single operator who wants the interface, and a
// silent failure that looks like a broken feature costs more than an
// unexpected tunnel.
// TunnelIdleTimeout is the keep-warm window: how long the tunnel stays up
// after the last owner interaction or dashboard request before it sleeps.
// CERAA_MINIAPP_TUNNEL_IDLE_MINUTES overrides it; 0 means always on, the
// escape hatch for an operator who would rather pay the idle connection.
func TunnelIdleTimeout() time.Duration {
	raw := strings.TrimSpace(envs.Get("MINIAPP_TUNNEL_IDLE_MINUTES"))
	if raw == "" {
		return 20 * time.Minute
	}
	minutes, err := strconv.Atoi(raw)
	if err != nil || minutes < 0 {
		return 20 * time.Minute
	}
	return time.Duration(minutes) * time.Minute
}

// SleepTunnelAtBoot disconnects a service a previous process left connected,
// without provisioning a client or creating state. On-demand means down until
// the owner shows up, including across a restart that inherited a live route.
func SleepTunnelAtBoot() {
	if recordedTunnelOrigin() == "" {
		return
	}
	command := strings.TrimSpace(envs.Get("OPENTUNNEL"))
	if command == "" {
		command, _ = provision.LookupOpentunnel()
	}
	if command == "" {
		return
	}
	env, err := tunnelEnv(false)
	if err != nil {
		return
	}
	if tunnelServiceState(command, env) == "stopped" {
		return
	}
	if err := runTunnelCommand(command, env, "down"); err != nil {
		warn("Mini App tunnel sleep at boot failed: " + err.Error())
	}
}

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
// saying. It is a path and a log line rather than an error, because the
// absence of a client is carried by the empty path and explained by that same
// line.
func tunnelCommand() (string, string) {
	if name := strings.TrimSpace(envs.Get("OPENTUNNEL")); name != "" {
		return name, ""
	}
	return provision.EnsureOpentunnel()
}

// resolveTunnelClient is the seam between StartTunnel and provisioning: the
// real one fetches a client, and a test supplies an answer without downloading
// anything to learn that a path is empty.
var resolveTunnelClient = tunnelCommand

// tunnelStateDir is where everything opentunnel owns for Ceraa lives: the
// identity, the route, the service state and the recorded origin. Keeping it
// under the data directory means uninstalling is deleting one folder, and
// keeping it separate from the operator's own opentunnel state means Ceraa
// never adopts, moves or disconnects a profile it did not create.
func tunnelStateDir() string {
	return filepath.Join(paths.DataDir(), "opentunnel")
}

// tunnelOriginPath is the recorded stable origin. It is written on every
// successful route add so doctor and a later boot can name the address
// without starting anything.
func tunnelOriginPath() string {
	return filepath.Join(tunnelStateDir(), "origin")
}

// tunnelEnv builds the isolated environment the client runs with.
//
// The client keeps state under the XDG config, data and state directories
// and a log under HOME/.local/state, so all of HOME and the XDG variables are
// pointed inside the state directory: nothing lands in the operator's real
// home, and the identity that makes the origin stable is exactly the one in
// Ceraa's data directory. Directories are mode 0700 because the identity
// includes certificate key material. With create false nothing is made, for
// read-only callers such as doctor that must not conjure state by asking.
func tunnelEnv(create bool) ([]string, error) {
	root := tunnelStateDir()
	dirs := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_DATA_HOME":   filepath.Join(root, "data"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"XDG_CACHE_HOME":  filepath.Join(root, "cache"),
	}
	if create {
		for _, dir := range append([]string{root}, mapValues(dirs)...) {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, err
			}
			// MkdirAll leaves an existing directory's mode alone, and a
			// directory created by an older, looser run must not stay loose
			// around key material.
			if err := os.Chmod(dir, 0o700); err != nil {
				return nil, err
			}
		}
	}
	// Allowlist, not the full environment: the tunnel client is a
	// downloaded child process and the daemon's environment carries bot
	// and provider credentials it has no business holding. What survives
	// is what a network client needs to run: path lookup, locale, time
	// zone, temp and CA locations, and the proxy settings an operator may
	// have configured for exactly this kind of egress.
	env := make([]string, 0, len(dirs)+16)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if _, replaced := dirs[name]; replaced {
			continue
		}
		if !tunnelEnvAllow(name) {
			continue
		}
		env = append(env, kv)
	}
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		env = append(env, name+"="+dirs[name])
	}
	return env, nil
}

// tunnelEnvAllow names the variables the tunnel child may inherit.
func tunnelEnvAllow(name string) bool {
	if strings.HasPrefix(name, "LC_") {
		return true
	}
	switch name {
	case "PATH", "LANG", "TZ", "TMPDIR", "USER", "LOGNAME", "SHELL",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy":
		return true
	}
	return false
}

func mapValues(m map[string]string) []string {
	values := make([]string, 0, len(m))
	for _, value := range m {
		values = append(values, value)
	}
	return values
}

// tunnelOriginFrom pulls the origin out of one line of the client's output.
//
// The acceptance test is the exact shape this surface asked for,
// https://miniapp.<id>.opentunnel.xyz, not merely the presence of an https
// link: the client prints other addresses of its own, and advertising one of
// those as the surface's address would send the button somewhere that is not
// the surface. Every candidate on the line is tested rather than only the
// first, and a candidate carrying a path is reduced to its origin.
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
		if validTunnelHost(host) {
			return marker + strings.ToLower(host)
		}
	}
	return ""
}

// validTunnelOrigin reports whether origin is exactly the shape route add
// prints for this surface.
func validTunnelOrigin(origin string) bool {
	host, found := strings.CutPrefix(origin, "https://")
	return found && host == strings.ToLower(host) && validTunnelHost(host)
}

func validTunnelHost(host string) bool {
	labels := strings.Split(strings.ToLower(host), ".")
	if len(labels) != 4 {
		return false
	}
	if labels[0] != tunnelRouteName || labels[2] != "opentunnel" || labels[3] != "xyz" {
		return false
	}
	id := labels[1]
	if id == "" || strings.HasPrefix(id, "-") || strings.HasSuffix(id, "-") {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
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

// persistTunnelOrigin records the stable origin beside the identity that
// produced it, mode 0600 like the rest of the state directory. A failure is
// reported but not fatal to a tunnel that is already up: the origin is known
// and usable, and the next route add writes it again.
func persistTunnelOrigin(origin string) {
	if err := writeTunnelOrigin(origin); err != nil {
		warn("Mini App tunnel origin not recorded: " + err.Error())
	}
}

func writeTunnelOrigin(origin string) error {
	root := tunnelStateDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(root, ".origin-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.WriteString(origin + "\n"); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, tunnelOriginPath())
}

// recordedTunnelOrigin is the origin a previous route add persisted, or ""
// when none has run or what is recorded is not an origin this surface would
// have asked for.
func recordedTunnelOrigin() string {
	raw, err := os.ReadFile(tunnelOriginPath())
	if err != nil {
		return ""
	}
	origin := strings.TrimSpace(string(raw))
	if !validTunnelOrigin(origin) {
		return ""
	}
	return origin
}

// lineSink turns the child's two streams into lines.
//
// Both point at one sink on purpose: which of them carries the announcement
// is a detail of the client's version, and guessing wrong means waiting for
// an address that arrived on the stream nobody is reading. The two copying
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
		s.recordLocked(strings.TrimRight(string(s.buf[:i]), "\r"))
		s.buf = s.buf[i+1:]
	}
	return len(p), nil
}

// flush records a final line that arrived without its newline, which is how
// a short command that prints its answer and exits may leave it.
func (s *lineSink) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return
	}
	s.recordLocked(strings.TrimRight(string(s.buf), "\r"))
	s.buf = nil
}

func (s *lineSink) recordLocked(text string) {
	s.tail = append(s.tail, text)
	if len(s.tail) > tunnelTail {
		s.tail = s.tail[len(s.tail)-tunnelTail:]
	}
	if s.line != nil {
		s.line(text)
	}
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

// tunnelFailure names what went wrong and carries the client's own last
// words, which are the part a person can act on.
func tunnelFailure(reason string, sink *lineSink) error {
	if last := sink.lastError(); last != "" {
		return fmt.Errorf("%s: %s", reason, last)
	}
	return errors.New(reason)
}

// tunnelLogPath is where the client's output is kept between restarts.
func tunnelLogPath() string {
	return filepath.Join(paths.DataDir(), "logs", "tunnel.log")
}

// openTunnelLog appends to the tunnel log. A log that cannot be opened is not
// a reason to refuse a tunnel, so a failure returns nil and the client's
// output stays on the sink alone.
func openTunnelLog() *os.File {
	path := tunnelLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil
	}
	return file
}

// Tunnel is one published route and the stable origin it answers at.
//
// Trust boundary: requests that arrive through the tunnel reach this surface
// from a loopback peer, because the client's background service is what
// connects to the local port. A loopback peer address therefore proves
// nothing about who is asking, and nothing here may treat it as local trust.
// The gate is the one in Handler: signed initData, or a session minted from
// it, checked the same way for tunneled and direct callers alike.
type Tunnel struct {
	origin  string
	command string
	env     []string

	mu     sync.Mutex
	closed bool
}

// Origin is where the surface is reachable from outside this machine. It is
// stable: the identity behind it persists, so restarts and purges come back
// to the same address.
func (t *Tunnel) Origin() string { return t.origin }

// Gone reports whether the background service has stopped serving the route.
//
// The origin is stable and keeps resolving whether or not anything is
// connected behind it, so trusting Origin alone advertises an address that
// answers nothing. The client's own status is the read that tells connected
// and connecting (alive, or on its way) from stopped and error (gone, and
// worth restarting). A tunnel this process already closed is gone without
// asking, and one with no client behind it, a stand-in in a test, is taken at
// its word.
func (t *Tunnel) Gone() bool {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return true
	}
	if t.command == "" {
		return false
	}
	switch tunnelServiceState(t.command, t.env) {
	case "connected", "connecting":
		return false
	default:
		return true
	}
}

// Close disconnects the service with down and waits for that to finish, so a
// shutdown never leaves the route published for a surface that has gone. The
// identity and route persist, so the next start returns the same origin.
// Closing twice, or closing a stand-in with no client, does nothing.
func (t *Tunnel) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	if t.command == "" {
		return
	}
	if err := runTunnelCommand(t.command, t.env, "down"); err != nil {
		warn("Mini App tunnel down failed: " + err.Error())
	}
}

// tunnelServiceState asks the client how its background service is doing and
// returns the state word it printed: connected, connecting, stopped, or
// "error" when the client could not be asked or did not answer in shape.
func tunnelServiceState(command string, env []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), tunnelCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, "--profile", tunnelProfile, "status")
	cmd.Env = env
	cmd.WaitDelay = tunnelDrain
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "error"
	}
	return parseTunnelServiceState(string(out))
}

func parseTunnelServiceState(output string) string {
	for _, line := range strings.Split(output, "\n") {
		rest, found := strings.CutPrefix(strings.TrimSpace(line), "Service:")
		if !found {
			continue
		}
		fields := strings.Fields(strings.ToLower(strings.TrimSpace(rest)))
		if len(fields) == 0 {
			return "error"
		}
		switch fields[0] {
		case "connected", "connecting", "stopped":
			return fields[0]
		default:
			return "error"
		}
	}
	return "error"
}

// runTunnelCommand runs one short profile command, down being the one that
// matters, with the isolated environment and a bounded wait.
func runTunnelCommand(command string, env []string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), tunnelCommandTimeout)
	defer cancel()
	full := append([]string{"--profile", tunnelProfile}, args...)
	cmd := exec.CommandContext(ctx, command, full...)
	cmd.Env = env
	cmd.WaitDelay = tunnelDrain
	out, err := cmd.CombinedOutput()
	if err != nil {
		if tail := lastLine(string(out)); tail != "" {
			return fmt.Errorf("%s: %s", strings.Join(args, " "), tail)
		}
		return fmt.Errorf("%s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func lastLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// startTunnel publishes address under the stable origin and returns once the
// client has said where that is.
//
// Route add is idempotent for the same target, updates the target when the
// port changes, and brings the background service up, so starting over an
// identity that already exists is the ordinary restart path rather than a
// special case. The wait is the whole point on a first run: the identity and
// its certificate are created here, and answering before the client prints
// the origin would mean handing out a guess. base cancels a wait still in
// flight, which is how shutdown avoids waiting out tunnelStartup.
func startTunnel(base context.Context, command, address string) (*Tunnel, error) {
	if command == "" {
		return nil, errors.New("no tunnel client to run")
	}
	if base == nil {
		base = context.Background()
	}
	target, err := tunnelTarget(address)
	if err != nil {
		return nil, err
	}
	env, err := tunnelEnv(true)
	if err != nil {
		return nil, fmt.Errorf("prepare tunnel state: %w", err)
	}
	ctx, cancel := context.WithTimeout(base, tunnelStartup)
	defer cancel()
	cmd := exec.CommandContext(ctx, command,
		"--profile", tunnelProfile, "route", "add", "--name", tunnelRouteName, target)
	cmd.Env = env
	cmd.WaitDelay = tunnelDrain

	sink := &lineSink{}
	origin := ""
	sink.line = func(text string) {
		if origin != "" {
			return
		}
		origin = tunnelOriginFrom(text)
	}
	logFile := openTunnelLog()
	if logFile != nil {
		defer logFile.Close()
		cmd.Stdout = io.MultiWriter(sink, logFile)
		cmd.Stderr = io.MultiWriter(sink, logFile)
	} else {
		cmd.Stdout = sink
		cmd.Stderr = sink
	}

	runErr := cmd.Run()
	sink.flush()
	if runErr != nil {
		reportTunnel(sink)
		switch {
		case base.Err() != nil:
			return nil, errors.New("the surface closed before the tunnel opened")
		case ctx.Err() == context.DeadlineExceeded:
			return nil, tunnelFailure("the tunnel client did not finish opening the tunnel in time", sink)
		default:
			return nil, tunnelFailure("the tunnel client could not open the tunnel", sink)
		}
	}
	if origin == "" {
		reportTunnel(sink)
		return nil, tunnelFailure("the tunnel client announced no address", sink)
	}
	persistTunnelOrigin(origin)
	return &Tunnel{origin: origin, command: command, env: env}, nil
}

// tunnelTarget reduces the surface address to the host:port route add takes.
// The server hands over http://127.0.0.1:port; a bare host:port is accepted
// as it stands.
func tunnelTarget(address string) (string, error) {
	target := strings.TrimSpace(address)
	target = strings.TrimPrefix(target, "http://")
	target = strings.TrimSuffix(target, "/")
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" {
		return "", fmt.Errorf("tunnel target %q is not a host:port address", address)
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		return "", fmt.Errorf("tunnel target %q has no usable port", address)
	}
	return target, nil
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
	// tunnelAttempts, tunnelRetryBudget and tunnelRetryBase shape the retry
	// of a start: three tries, a doubling pause between them, and no new try
	// once the budget is spent. Route add is idempotent and a first run may
	// spend most of tunnelStartup waiting for a certificate, so the budget
	// fits that wait plus a retry rather than cutting the first attempt's
	// successor off before it can answer.
	tunnelAttempts    = 3
	tunnelRetryBudget = 7 * time.Minute
	tunnelRetryBase   = 5 * time.Second
)

// TunnelStartWindow is the longest a StartTunnel call can take: the retry
// budget plus one start. Callers that time it out use this rather than their
// own guess.
const TunnelStartWindow = tunnelRetryBudget + tunnelStartup

// retryTunnel runs start until it succeeds, the attempts run out, or the
// budget does.
func retryTunnel(ctx context.Context, start func() (*Tunnel, error)) (*Tunnel, error) {
	return retryTunnelWithin(ctx, start, tunnelAttempts, tunnelRetryBudget, tunnelRetryBase)
}

// retryTunnelWithin is retryTunnel with the limits as parameters, so a test
// can run it without waiting out the real pauses.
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

// TunnelStatus is the tunnel's state as doctor reports it: what is installed,
// what state exists, which origin is recorded, and whether the service is
// connected. Reading it downloads nothing and creates no state.
type TunnelStatus struct {
	Enabled        bool
	DisabledReason string
	Binary         string
	BinaryNote     string
	StateDir       string
	StatePresent   bool
	Origin         string
	Service        string
}

// TunnelDoctorStatus gathers TunnelStatus without provisioning a client or
// starting the service. The service is only asked when a binary and state
// both exist, because asking a fresh profile would create the very state
// doctor is meant to merely observe.
func TunnelDoctorStatus() TunnelStatus {
	status := TunnelStatus{StateDir: tunnelStateDir(), Service: "not started"}
	switch {
	case !Enabled():
		status.DisabledReason = "the Mini App surface is disabled (CERAA_MINIAPP=0)"
	case !TunnelEnabled():
		status.DisabledReason = "the tunnel is disabled (CERAA_MINIAPP_TUNNEL=0)"
	default:
		status.Enabled = true
	}
	if entries, err := os.ReadDir(status.StateDir); err == nil && len(entries) > 0 {
		status.StatePresent = true
	}
	status.Origin = recordedTunnelOrigin()
	if override := strings.TrimSpace(envs.Get("OPENTUNNEL")); override != "" {
		status.Binary = override
		status.BinaryNote = "named by CERAA_OPENTUNNEL"
	} else {
		status.Binary, status.BinaryNote = provision.LookupOpentunnel()
	}
	if status.Binary != "" && status.StatePresent {
		if env, err := tunnelEnv(false); err == nil {
			status.Service = tunnelServiceState(status.Binary, env)
		} else {
			status.Service = "error"
		}
	}
	return status
}
