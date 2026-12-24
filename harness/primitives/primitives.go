package primitives

import (
	"ceraa/harness/redact"
	"ceraa/internal/agentcap"
	"ceraa/internal/envs"
	"ceraa/internal/pathguard"
	"ceraa/internal/paths"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// sanitizedEnv drops GODEBUG from the inherited environment, via the shared
// envs helper.
func sanitizedEnv() []string {
	return envs.Sanitized()
}

// PrimitiveResult is a unit of output from a primitive.
type PrimitiveResult struct {
	Content    string
	Error      string
	OutputPath string
}

// RunShell executes a bash command with bounded output.
func RunShell(command string, workDir string, timeout time.Duration) (PrimitiveResult, error) {
	return RunShellContext(context.Background(), command, workDir, timeout)
}

// shellState carries what one session's shell learned between calls: the
// working directory its commands last left, the variables they exported, and
// the ones they removed. Without it every bash call started a fresh shell and
// re-paid its own setup: an audit of 6,176 real tool calls found 1,730 that
// began with `cd` and 871 with `export`, nearly all of them re-establishing
// what the previous call already knew.
type shellState struct {
	cwd    string
	delta  []string // raw `declare -x ...` lines, one exported variable each
	unsets []string // variables the session's commands removed
}

// volatileEnvNames are recomputed by every shell, so carrying them between
// calls is noise: cd moves PWD, bash numbers its depth in SHLVL, and `_` holds
// the last argument of the previous command.
var volatileEnvNames = map[string]bool{"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true}

// shellState's fields are unexported, so a plain json.Marshal would silently
// write an empty object and a restart would load nothing. The codec carries
// the state through an exported shadow.
type shellStateJSON struct {
	Cwd    string   `json:"cwd"`
	Delta  []string `json:"delta,omitempty"`
	Unsets []string `json:"unsets,omitempty"`
}

func (s *shellState) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	return json.Marshal(shellStateJSON{Cwd: s.cwd, Delta: s.delta, Unsets: s.unsets})
}

func (s *shellState) UnmarshalJSON(data []byte) error {
	var shadow shellStateJSON
	if err := json.Unmarshal(data, &shadow); err != nil {
		return err
	}
	s.cwd, s.delta, s.unsets = shadow.Cwd, shadow.Delta, shadow.Unsets
	return nil
}

// shellStateStore keeps one state per key, a session id in practice. Calls from
// different sessions never share a shell, and two concurrent calls on one key
// each see the same starting state; whichever snapshots last wins.
var shellStateStore = struct {
	sync.Mutex
	m map[string]*shellState
}{m: map[string]*shellState{}}

// shellStateDir returns the directory shell state persists to across process
// restarts, or "" when persistence is off: without CERAA_SHELLSTATE_DIR the
// in-memory map still carries state within a process, but a restart starts
// the shell fresh, silently dropping the cwd and exported variables a
// long-running session had built up.
func shellStateDir() string {
	return strings.TrimSpace(envs.Raw("CERAA_SHELLSTATE_DIR"))
}

// shellStatePath maps a state key to its file. State keys are session ids in
// practice; any character outside a filename-safe set collapses so a hostile
// id cannot write outside the directory.
func shellStatePath(key string) (string, bool) {
	dir := shellStateDir()
	if dir == "" {
		return "", false
	}
	clean := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, key)
	return filepath.Join(dir, "shellstate", clean+".json"), true
}

func loadShellState(key string) *shellState {
	path, ok := shellStatePath(key)
	if !ok {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st shellState
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	// State persisted before the scrub existed can carry secret values;
	// they do not get replayed or re-saved from here.
	scrubShellState(&st)
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(path, 0o600)
	}
	return &st
}

func saveShellState(key string, st *shellState) {
	path, ok := shellStatePath(key)
	if !ok || st == nil {
		return
	}
	scrubShellState(st)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.Chmod(dir, 0o700)
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(dir, ".shellstate-*.tmp")
	if err != nil {
		return
	}
	tmp := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmp)
		return
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
	}
}

// scrubShellState drops delta lines that carry a secret value: a
// secret-shaped name, or any line the redactor would mask (a registered
// value or a credential shape under an innocent name like FOO). Shell
// state persists across calls and restarts, so a value captured here is
// a copy outside the secret store with none of its protections; the
// variable simply does not carry, and a later command that needs it
// re-derives it or asks for the secret by name.
func scrubShellState(st *shellState) {
	if st == nil {
		return
	}
	kept := st.delta[:0]
	for _, line := range st.delta {
		// Ocellus profile overrides never persist either: a group
		// session exporting OCELLUS_HOME at the owner's profile must
		// not have that replayed into its next shell (see
		// ocellusScopeEnv, which stamps the isolated profile afresh).
		if secretShapedEnv(exportName(line)) || ocellusOverrideEnv(exportName(line)) || redact.SecretsInText(line) != line {
			continue
		}
		kept = append(kept, line)
	}
	st.delta = kept
}

// ForgetShellState drops one session's shell state, in memory and on
// disk, for cascade delete. Exported variables can carry anything the
// session touched, so they go with it.
func ForgetShellState(key string) {
	if key == "" {
		return
	}
	shellStateStore.Lock()
	delete(shellStateStore.m, key)
	shellStateStore.Unlock()
	if path, ok := shellStatePath(key); ok {
		_ = os.Remove(path)
		_ = os.Remove(path + ".tmp")
	}
}

// ShellStateCwd reports the cwd the next state-scoped shell call under
// key will actually start in: the persisted cwd when it still exists
// and sits inside the allowed roots, else workDir. It mirrors the
// reset logic in runShell so callers resolving relative paths before
// dispatch (the rm snapshot capture) resolve them where bash will.
func ShellStateCwd(key, workDir string) string {
	if key == "" {
		return workDir
	}
	shellStateStore.Lock()
	state := shellStateStore.m[key]
	shellStateStore.Unlock()
	if state == nil {
		state = loadShellState(key)
	}
	if state == nil || state.cwd == "" {
		return workDir
	}
	if _, err := os.Stat(state.cwd); err != nil {
		return workDir
	}
	if !pathguard.WithinRoots(state.cwd, workDir) {
		return workDir
	}
	return state.cwd
}

// maxDeltaLines caps how much one session's exported-state delta may grow. A
// command that exports hundreds of variables is not carrying state, it is
// dumping output; past the cap the newer changes stop accumulating rather than
// letting one runaway export list shadow everything after it.
const maxDeltaLines = 128

func RunShellContext(parent context.Context, command string, workDir string, timeout time.Duration) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, nil, "", "", false)
}

// RunShellState runs a command on a shell whose working directory and exported
// variables survive between calls made under the same state key.
//
// The persistence is a wrapper, not a daemon: every call still spawns one bash
// process, but the wrapper first replays what earlier calls left behind (a cd
// and a source of the variables they exported), runs the command, and then
// snapshots the environment again so the next call inherits the difference. A
// command that exits early ends the capture, and the state simply stays as the
// previous call left it.
//
// extraEnv entries are injected per call and sit deliberately outside the
// captured state: a secret handed to one command must not silently become part
// of every later command's environment.
func RunShellState(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string, stateKey string) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, extraEnv, stateKey, "", false)
}

// RunShellStateScoped is RunShellState with the run's privacy scope, which
// decides what the shell's CLI capability may do. Empty scope earns the
// restricted op set, never the owner's.
func RunShellStateScoped(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string, stateKey, scope string) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, extraEnv, stateKey, scope, false)
}

// RunShellStateScopedWithHTTPHeaders is RunShellStateScoped for the
// model's own bash tool: scripted HTTP (curl, wget, python requests)
// carries browser-shaped default headers, explicit headers winning.
// Internal shell calls keep the plain runner, so an installer or a
// provider probe never grows an Origin it did not ask for. See
// httpheaders.go.
func RunShellStateScopedWithHTTPHeaders(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string, stateKey, scope string) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, extraEnv, stateKey, scope, true)
}

// RunShellContextWithEnv runs a command with extra environment entries.
//
// The entries are set on the child process only, so a value passed this way never
// appears in the command line — which means it cannot be read out of `ps` — and
// never enters this process's own environment.
func RunShellContextWithEnv(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, extraEnv, "", "", false)
}

func runShell(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string, stateKey, scope string, httpHeaders bool) (PrimitiveResult, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// The script travels on stdin, never in argv: `bash -c <script>`
	// puts the command and every replayed shell-state value in the
	// process list, readable by any local user through ps or /proc.
	// The command group reads /dev/null, the stdin it had under -c, so
	// it cannot consume the script itself; heredocs inside the command
	// still parse as part of the script.
	wrapped := "{\n" + command + "\n} </dev/null\n"
	var baseFile, snapFile *os.File
	// Snapshots carry the whole environment and the spool carries the
	// whole output, so both live in a private 0700 directory, not
	// loose in the shared temp dir.
	spoolDir, _ := os.MkdirTemp("", "ceraa-shell-*")
	if spoolDir != "" {
		_ = os.Chmod(spoolDir, 0o700)
	}
	var state *shellState
	var cwdReset string
	var shims *httpHeaderShims
	shimsTried := false
	if stateKey != "" {
		shellStateStore.Lock()
		state = shellStateStore.m[stateKey]
		shellStateStore.Unlock()
		// A fresh process has no in-memory state; the persisted copy from the
		// previous life of this session takes over where it left off.
		if state == nil {
			if persisted := loadShellState(stateKey); persisted != nil {
				shellStateStore.Lock()
				if existing, ok := shellStateStore.m[stateKey]; ok {
					state = existing
				} else {
					state = persisted
					shellStateStore.m[stateKey] = persisted
				}
				shellStateStore.Unlock()
			}
		}
		// A cwd a previous life of this session left behind can point outside
		// the container that runs now: after a reset the directory is gone,
		// the wrapper's `cd` fails silently into `|| true`, and every
		// relative path in the command drifts into the daemon's own working
		// directory. Reset to the caller's workDir and say so instead.
		if state != nil && state.cwd != "" {
			if _, err := os.Stat(state.cwd); err != nil {
				if workDir != "" {
					state.cwd = workDir
				} else {
					state.cwd = ""
				}
				cwdReset = "[shell state reset: previous cwd missing]"
			}
		}
		if state != nil && state.cwd != "" && !pathguard.WithinRoots(state.cwd, workDir) {
			// A persisted cwd outside the allowed roots (cd /etc in an
			// earlier life, or state planted before confinement) resets
			// to the session workdir instead of silently resuming there.
			if workDir != "" {
				state.cwd = workDir
			} else {
				state.cwd = ""
			}
			cwdReset = "[shell state reset: previous cwd outside allowed roots]"
		}
		scrubShellState(state)
		if httpHeaders {
			shims = setupHTTPHeaderShims(spoolDir, append(sanitizedEnv(), extraEnv...), state)
			shimsTried = true
		}
		if spoolDir != "" {
			baseFile, _ = os.CreateTemp(spoolDir, "base-*.snap")
			snapFile, _ = os.CreateTemp(spoolDir, "snap-*.snap")
		}
		if baseFile != nil && snapFile != nil {
			wrapped = buildShellWrapper(command, workDir, state, baseFile.Name(), snapFile.Name(), shimDir(shims), shimPyDir(shims))
		}
	}
	cmd := exec.CommandContext(ctx, "bash", "-s")
	cmd.Stdin = strings.NewReader(wrapped)
	// Kill the whole process group on cancel/timeout: bash alone dying
	// leaves its children holding the output pipe, and Run waits on
	// the pipe long after the context fired.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = append(sanitizedEnv(), extraEnv...)
	if httpHeaders && !shimsTried {
		shims = setupHTTPHeaderShims(spoolDir, cmd.Env, nil)
	}
	if shims != nil {
		// Last PATH wins in exec's dedup. A state-scoped shell also
		// re-prepends the shim dir in its wrapper, after replaying the
		// exported PATH a previous call left behind.
		cmd.Env = append(cmd.Env, "PATH="+shims.dir+string(os.PathListSeparator)+envValue(cmd.Env, "PATH"))
		pythonPath := shims.pyDir
		if existing := envValue(cmd.Env, "PYTHONPATH"); existing != "" {
			pythonPath += string(os.PathListSeparator) + existing
		}
		cmd.Env = append(cmd.Env, "PYTHONPATH="+pythonPath)
	}
	if stateKey != "" {
		// The shell knows which session it belongs to, so commands that
		// act on the current session (ceraa sessions export --current)
		// never need the model to know or invent its own id. Stamped
		// last so a stale inherited value cannot shadow it.
		cmd.Env = append(cmd.Env, "CERAA_SESSION_ID="+stateKey)
		// The CLI resolves config, store and daemon socket from the data
		// dir; stamp the daemon's own so an agent shell invoking
		// "$CERAA_BIN" sessions export reaches this install, not a
		// HOME-derived guess. CERAA_SESSION_FILE rides the allowlist
		// when the daemon was given one explicitly.
		cmd.Env = append(cmd.Env, "CERAA_HOME="+paths.DataDir())
		// The binary may not be on PATH (a flat sandbox binary), so the
		// shell also carries its own path: "$CERAA_BIN" sessions export.
		if self, err := os.Executable(); err == nil {
			cmd.Env = append(cmd.Env, "CERAA_BIN="+self)
		}
		// CERAA_BIN alone was an unauthenticated admin CLI: any shell
		// could export any session or delete secrets. The capability
		// beside it is what the CLI checks with the daemon, scoped to
		// this session and the run's op set, minted fresh per call.
		if token := agentcap.Mint(stateKey, scope); token != "" {
			redact.RegisterLiteral(token)
			cmd.Env = append(cmd.Env, agentcap.EnvName+"="+token)
		}
	}
	// A non-owner scope gets its own ocellus profile, stamped last so
	// neither the inherited environment nor a per-command injection can
	// point the browser back at the owner's authenticated profile.
	if ocellusEnv := ocellusScopeEnv(scope); len(ocellusEnv) > 0 {
		cmd.Env = append(cmd.Env, ocellusEnv...)
	}
	if workDir != "" && stateKey == "" {
		cmd.Dir = workDir
	}
	output := newBoundedOutput(4096, 4096)
	var file *os.File
	if spoolDir != "" {
		file, _ = os.CreateTemp(spoolDir, "output-*.log")
	}
	var spool *redactingWriter
	var writer io.Writer = output
	if file != nil {
		// The spool is redacted as it is written, line by line, so an
		// unredacted copy never sits on disk waiting for a caller to
		// scrub it after the fact.
		spool = &redactingWriter{w: file}
		writer = io.MultiWriter(spool, output)
	}
	cmd.Stdout = writer
	cmd.Stderr = writer
	err := cmd.Run()
	content := output.String()
	if stateKey != "" && baseFile != nil && snapFile != nil {
		if next, ok := captureShellState(baseFile.Name(), snapFile.Name(), content, state, envNames(append(extraEnv, "CERAA_SESSION_ID=", "CERAA_BIN=", agentcap.EnvName+"=", "OCELLUS_HOME=", "OCELLUS_PROFILE_DIR=", "OCELLUS_CREDENTIALS=")), shimScrubPrefixes(shims)); ok {
			shellStateStore.Lock()
			shellStateStore.m[stateKey] = next
			shellStateStore.Unlock()
			// Persist the delta so a restart inherits it; best effort, a
			// failed write only loses the next restart's warm start.
			saveShellState(stateKey, next)
			content = statelessOutput(content)
			if next.cwd != "" && !sameCwd(next.cwd, workDir) {
				content = strings.TrimRight(content, "\n") + "\n[cwd: " + next.cwd + "]"
			}
		}
	}
	for _, f := range []*os.File{baseFile, snapFile} {
		if f != nil {
			name := f.Name()
			f.Close()
			os.Remove(name)
		}
	}
	// Only keep the temp log file and expose OutputPath when output exceeded
	// the bounded buffer; short commands already return complete stdout/stderr.
	outputPath := ""
	if file != nil {
		logPath := file.Name()
		if spool != nil {
			spool.Flush()
		}
		_ = file.Chmod(0o600)
		_ = file.Close()
		if output.Truncated() {
			outputPath = logPath
		} else {
			_ = os.Remove(logPath)
			_ = os.Remove(spoolDir)
		}
	} else if spoolDir != "" {
		_ = os.Remove(spoolDir)
	}
	if cwdReset != "" {
		if strings.TrimSpace(content) == "" {
			content = cwdReset
		} else {
			content = strings.TrimRight(content, "\n") + "\n" + cwdReset
		}
	}
	result := PrimitiveResult{Content: content, OutputPath: outputPath}
	if err != nil {
		result.Error = explainExit(err.Error(), content, cmd.Env, command, stateDeltaPath(state))
	}
	if ctx.Err() != nil {
		result.Error = ctx.Err().Error()
	}
	return result, err
}

// buildShellWrapper wraps a command with the replay-and-capture preamble and
// postamble that give one call the state of the calls before it.
func buildShellWrapper(command, workDir string, state *shellState, basePath, snapPath, shimPath, shimPyPath string) string {
	var b strings.Builder
	b.WriteString("__ceraa_base=" + shQuote(basePath) + "\n")
	b.WriteString("__ceraa_snap=" + shQuote(snapPath) + "\n")
	if state != nil && state.cwd != "" {
		b.WriteString("cd " + shQuote(state.cwd) + " 2>/dev/null || true\n")
	} else if workDir != "" {
		b.WriteString("cd " + shQuote(workDir) + " 2>/dev/null || true\n")
	}
	if state != nil {
		for _, name := range state.unsets {
			if name != "" {
				b.WriteString("unset " + shQuote(name) + " 2>/dev/null\n")
			}
		}
		// The delta replays inline: the lines come straight from `export -p`,
		// one `declare -x ...` each, and sourcing them through a temp file
		// deleted the file before the command ever ran (the remove was
		// deferred to this function's return), so exported variables never
		// actually carried between calls.
		for _, line := range state.delta {
			b.WriteString(line + "\n")
		}
	}
	if shimPath != "" {
		// After the delta replay, so an exported PATH from an earlier
		// call cannot shadow the HTTP header shims, and before the base
		// snapshot, so the shim dir itself never reads as a change the
		// command made. captureShellState also scrubs it out of any
		// PATH the command does export.
		b.WriteString("export PATH=" + shQuote(shimPath) + ":\"$PATH\"\n")
	}
	if shimPyPath != "" {
		// PYTHONPATH as well as the python shim: activating a venv
		// puts its bin ahead of the shim dir, and a direct
		// .venv/bin/python never looks at PATH at all. The
		// sitecustomize on this path is what covers those.
		b.WriteString("export PYTHONPATH=" + shQuote(shimPyPath) + "${PYTHONPATH:+:$PYTHONPATH}\n")
	}
	b.WriteString("export -p > \"$__ceraa_base\" 2>/dev/null\n")
	b.WriteString("{\n" + command + "\n} </dev/null\n")
	b.WriteString("__ceraa_rc=$?\n")
	b.WriteString("export -p > \"$__ceraa_snap\" 2>/dev/null\n")
	b.WriteString("printf '\n__CERAA_STATE__%s\n' \"$__ceraa_rc\"\n")
	b.WriteString("printf '__CERAA_CWD__%s\n' \"$PWD\"\n")
	b.WriteString("exit \"$__ceraa_rc\"\n")
	return b.String()
}

// shQuote single-quotes a string for use inside the wrapper script.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// captureShellState reads the before and after environment snapshots and the
// command output carrying the state markers, and returns the state the next
// call under this key should start from.
//
// The delta is carried as the raw `declare -x ...` lines bash itself printed,
// so the next call sources bash's own rendering of the value rather than one
// this code re-quoted. A variable that was removed re-enters through the
// process environment on the next call, so removals are recorded and replayed
// as unsets; injected extraEnv names are excluded from both directions.
func captureShellState(basePath, snapPath, out string, prev *shellState, excluded map[string]bool, scrubPathPrefixes []string) (*shellState, bool) {
	marker := "\n__CERAA_STATE__"
	idx := strings.LastIndex(out, marker)
	if idx < 0 {
		return nil, false
	}
	rest := out[idx+len(marker):]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return nil, false
	}
	rcLine := rest[:nl]
	if strings.Trim(rcLine, "0123456789") != "" {
		return nil, false
	}
	cwd := ""
	tail := rest[nl+1:]
	if strings.HasPrefix(tail, "__CERAA_CWD__") {
		if e := strings.IndexByte(tail, '\n'); e >= 0 {
			cwd = strings.TrimPrefix(tail[:e], "__CERAA_CWD__")
		}
	}
	baseLines := snapshotLines(basePath)
	snapLines := snapshotLines(snapPath)
	baseSet := map[string]string{}
	snapSet := map[string]string{}
	for _, l := range baseLines {
		if n := exportName(l); n != "" {
			baseSet[n] = scrubPathLine(l, scrubPathPrefixes)
		}
	}
	for _, l := range snapLines {
		if n := exportName(l); n != "" {
			snapSet[n] = scrubPathLine(l, scrubPathPrefixes)
		}
	}
	nextDelta := map[string]string{}
	if prev != nil {
		for _, l := range prev.delta {
			l = scrubPathLine(l, scrubPathPrefixes)
			if n := exportName(l); n != "" {
				if _, there := snapSet[n]; there && !secretShapedEnv(n) && redact.SecretsInText(l) == l {
					nextDelta[n] = l
				}
			}
		}
	}
	for n, l := range snapSet {
		if baseSet[n] == l || excluded[n] || volatileEnvNames[n] || secretShapedEnv(n) {
			continue
		}
		// The name can be innocent while the value is a stored secret
		// or a credential shape; either way it does not persist.
		if redact.SecretsInText(l) != l {
			continue
		}
		nextDelta[n] = l
	}
	var unsets []string
	if prev != nil {
		unsets = append(unsets, prev.unsets...)
	}
	for n := range baseSet {
		if _, there := snapSet[n]; there {
			continue
		}
		if excluded[n] || volatileEnvNames[n] {
			continue
		}
		if _, wasDelta := nextDelta[n]; wasDelta {
			delete(nextDelta, n)
			continue
		}
		unsets = append(unsets, n)
	}
	next := &shellState{cwd: cwd}
	for _, l := range nextDelta {
		next.delta = append(next.delta, l)
	}
	sort.Strings(next.delta)
	if len(next.delta) > maxDeltaLines {
		next.delta = next.delta[:maxDeltaLines]
	}
	seen := map[string]bool{}
	for _, n := range unsets {
		if n == "" || seen[n] || volatileEnvNames[n] || excluded[n] {
			continue
		}
		if _, inDelta := nextDelta[n]; inDelta {
			continue
		}
		seen[n] = true
		next.unsets = append(next.unsets, n)
	}
	if next.cwd == "" && prev != nil {
		next.cwd = prev.cwd
	}
	return next, true
}

// snapshotLines reads one export -p snapshot, one variable per line.
func snapshotLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, "declare -x") {
			lines = append(lines, l)
		}
	}
	return lines
}

// exportName names the variable a `declare -x` line declares, without touching
// the value: the name ends at the first `=`, and the last word before it is the
// name whatever flags the declare carried.
func exportName(line string) string {
	i := strings.Index(line, "=")
	if i <= 0 {
		return ""
	}
	fields := strings.Fields(line[:i])
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// envNames names the variables an extraEnv list injects, KEY=VALUE entries and
// all.
func envNames(extraEnv []string) map[string]bool {
	out := map[string]bool{}
	for _, e := range extraEnv {
		if i := strings.IndexByte(e, '='); i > 0 {
			out[e[:i]] = true
		}
	}
	return out
}

// sameCwd reports whether the shell's working directory is the one the call
// declared. A relative workDir resolves from the process cwd, which is also
// how the wrapper's own cd resolves it, so Abs is the comparison the shell
// itself performs; an empty workDir means the process cwd.
func sameCwd(cwd, workDir string) bool {
	root, _ := filepath.Abs(workDir)
	return cwd == root
}

// statelessOutput strips the state markers captureShellState added, so the
// model sees only what its command printed.
func statelessOutput(out string) string {
	idx := strings.LastIndex(out, "\n__CERAA_STATE__")
	if idx < 0 {
		return out
	}
	return out[:idx]
}

// redactingWriter scrubs each line through the redactor before it
// reaches the spool file. A partial line is held until its newline; a
// line longer than the holdback flushes all but a tail, so a secret
// split across writes still lands in one scrubbed piece unless it is
// longer than the holdback itself.
type redactingWriter struct {
	w   io.Writer
	buf []byte
}

const spoolHoldback = 8192

func (r *redactingWriter) Write(data []byte) (int, error) {
	r.buf = append(r.buf, data...)
	for {
		i := indexByte(r.buf, '\n')
		if i < 0 {
			break
		}
		line := r.buf[:i+1]
		if _, err := io.WriteString(r.w, redact.SecretsInText(string(line))); err != nil {
			return len(data), err
		}
		r.buf = append(r.buf[:0], r.buf[i+1:]...)
	}
	if len(r.buf) > spoolHoldback*2 {
		cut := len(r.buf) - spoolHoldback
		if _, err := io.WriteString(r.w, redact.SecretsInText(string(r.buf[:cut]))); err != nil {
			return len(data), err
		}
		r.buf = append(r.buf[:0], r.buf[cut:]...)
	}
	return len(data), nil
}

// Flush writes the held partial line, scrubbed.
func (r *redactingWriter) Flush() {
	if len(r.buf) == 0 {
		return
	}
	_, _ = io.WriteString(r.w, redact.SecretsInText(string(r.buf)))
	r.buf = nil
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

type boundedOutput struct {
	head      []byte
	tail      []byte
	total     int
	headLimit int
	tailLimit int
}

func newBoundedOutput(headLimit, tailLimit int) *boundedOutput {
	return &boundedOutput{headLimit: headLimit, tailLimit: tailLimit}
}

func (b *boundedOutput) Write(data []byte) (int, error) {
	b.total += len(data)
	remaining := b.headLimit - len(b.head)
	if remaining > 0 {
		if len(data) <= remaining {
			b.head = append(b.head, data...)
		} else {
			b.head = append(b.head, data[:remaining]...)
		}
	}
	b.tail = append(b.tail, data...)
	if len(b.tail) > b.tailLimit {
		b.tail = append([]byte(nil), b.tail[len(b.tail)-b.tailLimit:]...)
	}
	return len(data), nil
}

// Truncated reports whether the head and tail together cannot carry the
// whole output. The budget is the sum of both windows: triggering on the
// head alone made a 5,000-byte output render as head plus tail with the
// middle duplicated, about 8.2 KB for 5 KB of output.
func (b *boundedOutput) Truncated() bool {
	return b.total > b.headLimit+b.tailLimit
}

func (b *boundedOutput) String() string {
	if !b.Truncated() {
		if b.total <= len(b.head) {
			return string(b.head)
		}
		// The output outgrew the head but fits head plus tail, so the two
		// windows overlap. Drop the overlapped prefix of the tail and the
		// result is the output verbatim, with nothing duplicated.
		overlap := len(b.head) + len(b.tail) - b.total
		if overlap < 0 {
			overlap = 0
		}
		if overlap > len(b.tail) {
			overlap = len(b.tail)
		}
		return string(b.head) + string(b.tail[overlap:])
	}
	var out strings.Builder
	out.Write(b.head)
	out.WriteString("\n...[output truncated]...\n")
	out.Write(b.tail)
	return out.String()
}

// ReadFile reads a file from disk, limited to 5MB.
func ReadFile(path string) (PrimitiveResult, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return PrimitiveResult{Error: err.Error()}, err
	}
	if len(b) > 5*1024*1024 {
		return PrimitiveResult{Content: string(b[:5*1024*1024])}, nil
	}
	return PrimitiveResult{Content: string(b)}, nil
}

// explainMissingBinary names the substitute when a command is not installed.
//
// A real session ran `rg` twice and got "command not found" both times before
// being told to use a tool that is not there. Provisioning covers the common
// case, so this fires only when it failed, and then the useful thing to say is
// how to install it rather than what to use instead.
//
// The hint goes in the error, not in the prompt. Whether a binary is installed is
// a property of the deployment, and putting it in the system prompt would put
// per-environment text in the cached prefix, which is where volatile content does
// the most damage.
func explainMissingBinary(output, errText string) string {
	if !strings.Contains(output, "command not found") {
		return errText
	}
	hint := ""
	switch {
	case strings.Contains(output, "rg: command not found"):
		hint = "ripgrep is not installed. Ceraa provisions it automatically; if this persists, install it with: apt-get install ripgrep"
	case strings.Contains(output, "fd: command not found"):
		hint = "fd is not installed here; use find"
	case strings.Contains(output, "fd: No such file"):
		hint = "fd is not installed here; use find"
	case strings.Contains(output, "jq: command not found"):
		hint = "jq is not installed here; use rg for text and a python3 -c one-liner for JSON"
	}
	if hint == "" {
		return errText
	}
	return errText + " - " + hint
}

// explainExit decodes the shell exit statuses the container itself causes,
// so a dead command says why it died instead of quoting a bare code.
//
// 137 is SIGKILL. In a cgroup-capped container the usual killer is the OOM
// killer taking a batch job down mid-array. 127 is "command not found", and
// the drift case behind it is a PATH entry that survived while its target
// did not: a venv's python3 is a symlink into the old container's /usr/bin,
// and the fresh container has no such file. Naming the broken link turns a
// dead end into a one-line diagnosis.
func explainExit(errText, output string, env []string, command, extraPath string) string {
	msg := explainMissingBinary(output, errText)
	if strings.Contains(errText, "exit status 137") || strings.Contains(errText, "signal: killed") {
		msg += " - process killed (SIGKILL / likely out of memory; reduce batch or array size, or stream the work in chunks)"
	}
	if strings.Contains(errText, "exit status 127") {
		if link := brokenSymlinkOnPath(env, extraPath, command); link != "" {
			msg += " - " + link
		}
	}
	return msg
}

// brokenSymlinkOnPath walks the command's bare words and, when one resolves
// through PATH to a symlink whose target is gone, names the link and the
// missing target. Words that are assignments, flags, or paths are skipped:
// only a bare command name reaches the exec that produces exit status 127.
// The search covers the child env's PATH first, then the PATH the shell
// state replayed, since the replay happens inside the shell and a venv dir
// the previous session exported is visible only there.
func brokenSymlinkOnPath(env []string, extraPath, command string) string {
	// A PATH the shell state replayed replaces the child env's PATH: the
	// delta is the full assignment the wrapper sourced before the command
	// ran, so it is the PATH the failing exec actually saw.
	search := extraPath
	if search == "" {
		search = pathFromEnv(env)
	}
	for _, word := range strings.Fields(command) {
		if strings.HasPrefix(word, "-") || strings.Contains(word, "/") || isEnvAssignment(word) {
			continue
		}
		for _, dir := range filepath.SplitList(search) {
			if dir == "" {
				continue
			}
			candidate := filepath.Join(dir, word)
			info, err := os.Lstat(candidate)
			if err != nil {
				continue
			}
			if info.Mode()&os.ModeSymlink == 0 {
				break // a real file sits here under this name; not this word
			}
			target, err := os.Readlink(candidate)
			if err != nil {
				continue
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(dir, target)
			}
			if _, err := os.Stat(target); err == nil {
				break // the link resolves; this word is not the problem
			}
			return word + " resolves to " + candidate + ", a broken symlink pointing to " + target + ", which does not exist (environment drift, usually after a container reset; recreate the venv or reinstall the tool)"
		}
	}
	return ""
}

// pathFromEnv reads PATH from the env slice the child actually ran with,
// falling back to this process's PATH when the slice carries none.
func pathFromEnv(env []string) string {
	for _, entry := range env {
		if strings.HasPrefix(entry, "PATH=") {
			return strings.TrimPrefix(entry, "PATH=")
		}
	}
	return envs.Raw("PATH")
}

// stateDeltaPath pulls a PATH value out of the exported-state delta the
// wrapper replays. The replay happens inside the shell, not in the child's
// env, so a venv directory the previous session put on PATH is visible only
// here.
func stateDeltaPath(state *shellState) string {
	if state == nil {
		return ""
	}
	for _, line := range state.delta {
		if !strings.HasPrefix(line, "declare -x PATH=") {
			continue
		}
		value := strings.TrimPrefix(line, "declare -x PATH=")
		return strings.Trim(value, "\"")
	}
	return ""
}

func isEnvAssignment(word string) bool {
	eq := strings.Index(word, "=")
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := word[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// secretShapedEnv names variables whose values must not persist in shell
// state across calls: an exported key in one command is not consent for
// every later command, or a restart, to carry it.
func secretShapedEnv(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return strings.HasPrefix(upper, "CERAA_") && upper != "CERAA_WORKSPACE_ROOT" && upper != "CERAA_FILES_DIR" && upper != "CERAA_ALLOWED_ROOTS"
}

// ocellusOverrideEnv names the variables that relocate the ocellus
// browser profile and credential store.
func ocellusOverrideEnv(name string) bool {
	switch name {
	case "OCELLUS_HOME", "OCELLUS_PROFILE_DIR", "OCELLUS_CREDENTIALS":
		return true
	}
	return false
}

// ocellusScopeEnv isolates the ocellus browser profile by privacy scope.
// The profile is authenticated state: cookies, stored credentials, a
// warm daemon. Before this every scope shared the owner's profile, so a
// group run could browse as the owner and read back what the profile
// held. The owner scope (and the empty legacy scope of local surfaces)
// keeps the default profile the operator logged into; every other scope
// gets a private home under the data dir, named by a hash of the scope
// so a group id never becomes a path. Inline overrides in a command are
// gated by the permission table (companionShellRisky); this stamp is
// what makes the default safe.
func ocellusScopeEnv(scope string) []string {
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == "owner" {
		return nil
	}
	sum := sha256.Sum256([]byte(scope))
	home := filepath.Join(paths.DataDir(), "ocellus", hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(home, 0o700); err != nil {
		// No isolated home, no browser profile at all: point at a
		// path that cannot be the owner's rather than falling back
		// to the shared default.
		home = filepath.Join(os.TempDir(), "ceraa-ocellus-"+hex.EncodeToString(sum[:8]))
		_ = os.MkdirAll(home, 0o700)
	}
	_ = os.Chmod(home, 0o700)
	return []string{
		"OCELLUS_HOME=" + home,
		"OCELLUS_PROFILE_DIR=" + filepath.Join(home, "browser", "profile"),
		"OCELLUS_CREDENTIALS=" + filepath.Join(home, "credentials.json"),
	}
}
