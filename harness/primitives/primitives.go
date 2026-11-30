package primitives

import (
	"ceraa/internal/envs"
	"encoding/json"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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
	return strings.TrimSpace(os.Getenv("CERAA_SHELLSTATE_DIR"))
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
	return &st
}

func saveShellState(key string, st *shellState) {
	path, ok := shellStatePath(key)
	if !ok || st == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
	}
}

// maxDeltaLines caps how much one session's exported-state delta may grow. A
// command that exports hundreds of variables is not carrying state, it is
// dumping output; past the cap the newer changes stop accumulating rather than
// letting one runaway export list shadow everything after it.
const maxDeltaLines = 128

func RunShellContext(parent context.Context, command string, workDir string, timeout time.Duration) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, nil, "")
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
	return runShell(parent, command, workDir, timeout, extraEnv, stateKey)
}

// RunShellContextWithEnv runs a command with extra environment entries.
//
// The entries are set on the child process only, so a value passed this way never
// appears in the command line — which means it cannot be read out of `ps` — and
// never enters this process's own environment.
func RunShellContextWithEnv(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string) (PrimitiveResult, error) {
	return runShell(parent, command, workDir, timeout, extraEnv, "")
}

func runShell(parent context.Context, command string, workDir string, timeout time.Duration, extraEnv []string, stateKey string) (PrimitiveResult, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	wrapped := command
	var baseFile, snapFile *os.File
	var state *shellState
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
		baseFile, _ = os.CreateTemp("", "ceraa-shell-base-*.snap")
		snapFile, _ = os.CreateTemp("", "ceraa-shell-snap-*.snap")
		if baseFile != nil && snapFile != nil {
			wrapped = buildShellWrapper(command, workDir, state, baseFile.Name(), snapFile.Name())
		}
	}
	cmd := exec.CommandContext(ctx, "bash", "-c", wrapped)
	cmd.Env = append(sanitizedEnv(), extraEnv...)
	if workDir != "" && stateKey == "" {
		cmd.Dir = workDir
	}
	output := newBoundedOutput(4096, 4096)
	file, _ := os.CreateTemp("", "ceraa-shell-*.log")
	var writer io.Writer = output
	if file != nil {
		writer = io.MultiWriter(file, output)
	}
	cmd.Stdout = writer
	cmd.Stderr = writer
	err := cmd.Run()
	content := output.String()
	if stateKey != "" && baseFile != nil && snapFile != nil {
		if next, ok := captureShellState(baseFile.Name(), snapFile.Name(), content, state, envNames(extraEnv)); ok {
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
		_ = file.Close()
		if output.Truncated() {
			outputPath = logPath
		} else {
			_ = os.Remove(logPath)
		}
	}
	result := PrimitiveResult{Content: content, OutputPath: outputPath}
	if err != nil {
		result.Error = explainMissingBinary(content, err.Error())
	}
	if ctx.Err() != nil {
		result.Error = ctx.Err().Error()
	}
	return result, err
}

// buildShellWrapper wraps a command with the replay-and-capture preamble and
// postamble that give one call the state of the calls before it.
func buildShellWrapper(command, workDir string, state *shellState, basePath, snapPath string) string {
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
	b.WriteString("export -p > \"$__ceraa_base\" 2>/dev/null\n")
	b.WriteString("{\n" + command + "\n}\n")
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
func captureShellState(basePath, snapPath, out string, prev *shellState, excluded map[string]bool) (*shellState, bool) {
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
			baseSet[n] = l
		}
	}
	for _, l := range snapLines {
		if n := exportName(l); n != "" {
			snapSet[n] = l
		}
	}
	nextDelta := map[string]string{}
	if prev != nil {
		for _, l := range prev.delta {
			if n := exportName(l); n != "" {
				if _, there := snapSet[n]; there {
					nextDelta[n] = l
				}
			}
		}
	}
	for n, l := range snapSet {
		if baseSet[n] == l || excluded[n] || volatileEnvNames[n] {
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

func (b *boundedOutput) Truncated() bool {
	return b.total > b.headLimit
}

func (b *boundedOutput) String() string {
	if !b.Truncated() {
		return string(b.head)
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

// GlobFiles lists directory entries via glob.
func GlobFiles(pattern string) (PrimitiveResult, error) {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return PrimitiveResult{Error: err.Error()}, err
	}
	return PrimitiveResult{Content: joinPaths(matches)}, nil
}

func joinPaths(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	result := paths[0]
	for _, p := range paths[1:] {
		result += "\n" + p
	}
	return result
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
