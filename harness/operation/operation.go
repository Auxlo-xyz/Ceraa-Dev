package operation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ceraa/internal/envs"

	"ceraa/harness/document"
	"ceraa/harness/event"
	"ceraa/harness/goal"
	"ceraa/harness/llm"
	"ceraa/harness/primitives"
	"ceraa/harness/question"
	"ceraa/harness/redact"
	"ceraa/harness/todo"
	"ceraa/internal/pathguard"
	"ceraa/internal/secret"
)

// Spec describes work to be done.
type Spec struct {
	Type string         `json:"type"`
	Args map[string]any `json:"args,omitempty"`
}

// Status tracks the lifecycle of an operation.
type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

// IsTerminal reports whether the operation has reached an end state.
func (s Status) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusCanceled:
		return true
	}
	return false
}

// Operation is the unit of durable work.
type Operation struct {
	ID     string `json:"id"`
	Spec   Spec   `json:"spec"`
	Status Status `json:"status"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
	// StateKey names the shell state this operation runs against: the working
	// directory and exported variables one call leaves are what the next call
	// under the same key starts from. Empty keeps the fresh shell every call
	// has always had.
	StateKey string `json:"state_key,omitempty"`
	// Scope is the run's privacy scope, carried so the shell capability
	// minted for it matches who the run acts for. Stamped by the runner
	// after Translate; a model argument can never set it.
	Scope string `json:"scope,omitempty"`
}

// Manager runs operations. Results stream back on Results().
type Manager interface {
	Add(op Operation)
	Cancel(id string)
	Results() <-chan ResultEvent
}

// resolveUsableSecret reads a secret the model is permitted to use.
//
// A reserved name is Ceraa's own credential: a tool that could read one
// hands the model the account, and one that could read a bot token
// would own the host. Every refusal reads the same, though: reserved,
// unknown, unreadable, and empty are one "no usable secret" to the
// model, because distinguishing them is an existence oracle for names
// the model cannot list. Suggestions come from the user-secret names
// list_secrets already shows, so they disclose nothing new.
func resolveUsableSecret(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("give the stored secret name")
	}
	unusable := func() (string, error) {
		similar := secret.SimilarUser(name, 5)
		if len(similar) == 0 {
			return "", fmt.Errorf("no usable secret named %q; call list_secrets for the stored names, or the person can add one with /setsecret", name)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "no usable secret named %q; closest stored names:", name)
		for _, meta := range similar {
			b.WriteString("\n" + meta.Describe())
		}
		return "", fmt.Errorf("%s", b.String())
	}
	if secret.IsInternal(name) {
		return unusable()
	}
	value, err := secret.Get(name)
	if err != nil || strings.TrimSpace(value) == "" {
		return unusable()
	}
	// Armed here as well as at store open and on create, so a short
	// user secret is scrubbed at word boundaries before it can print.
	redact.RegisterSecretValue(value)
	return value, nil
}

// MaxSecretBindings caps one command at five stored credentials. The cap is
// a deliberate blast-radius limit: a deployment may need several credentials
// at once, but one call should not become a way to sweep the whole store into
// a child process.
const MaxSecretBindings = 5

// SecretBinding names one stored secret and the environment variable it is
// injected as. It carries references only, never a value, so it is safe in a
// persisted spec.
type SecretBinding struct {
	Secret string
	EnvVar string
}

// SecretBindingsFromArgs parses the legacy secret/env_var pair and the
// secrets/env_vars arrays into one canonical list. Both forms may be combined,
// up to MaxSecretBindings in total. env_vars is parallel to secrets; a blank
// entry, or no env_vars at all, defaults from the secret name. Duplicate
// environment names are refused because the later value would silently shadow
// the earlier one in the child.
func SecretBindingsFromArgs(args map[string]any) ([]SecretBinding, error) {
	var bindings []SecretBinding
	if raw, present := args["secret"]; present && raw != nil {
		name, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("secret must be a stored secret name")
		}
		if strings.TrimSpace(name) != "" {
			envVar, err := secretEnvVarArg(args, "env_var")
			if err != nil {
				return nil, err
			}
			bindings = append(bindings, SecretBinding{Secret: strings.TrimSpace(name), EnvVar: envVar})
		} else if _, hasEnv := args["env_var"]; hasEnv {
			return nil, fmt.Errorf("give the stored secret name")
		}
	} else if _, hasEnv := args["env_var"]; hasEnv {
		// An env_var with no secret names nothing to inject.
		if envVar, _ := args["env_var"].(string); strings.TrimSpace(envVar) != "" {
			return nil, fmt.Errorf("give the stored secret name")
		}
	}

	names, err := secretStringListArg(args, "secrets")
	if err != nil {
		return nil, err
	}
	envVars, err := secretStringListArg(args, "env_vars")
	if err != nil {
		return nil, err
	}
	if len(envVars) > 0 && len(envVars) != len(names) {
		return nil, fmt.Errorf("env_vars must match secrets one for one, got %d env_vars for %d secrets", len(envVars), len(names))
	}
	for i, name := range names {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("secrets[%d] must be a stored secret name", i)
		}
		envVar := ""
		if i < len(envVars) {
			envVar = strings.TrimSpace(envVars[i])
		}
		bindings = append(bindings, SecretBinding{Secret: strings.TrimSpace(name), EnvVar: envVar})
	}

	if len(bindings) == 0 {
		return nil, fmt.Errorf("give at least one stored secret name")
	}
	if len(bindings) > MaxSecretBindings {
		return nil, fmt.Errorf("at most %d stored secrets per command, got %d", MaxSecretBindings, len(bindings))
	}
	seen := make(map[string]string, len(bindings))
	for i := range bindings {
		if bindings[i].EnvVar == "" {
			bindings[i].EnvVar = DefaultSecretEnvVarName(bindings[i].Secret)
		}
		if !ValidSecretEnvVarName(bindings[i].EnvVar) {
			return nil, fmt.Errorf("env_var must be an environment variable name, got %q", bindings[i].EnvVar)
		}
		if previous, duplicate := seen[bindings[i].EnvVar]; duplicate {
			return nil, fmt.Errorf("env_var %q is used for both %q and %q; give each secret its own env_var", bindings[i].EnvVar, previous, bindings[i].Secret)
		}
		seen[bindings[i].EnvVar] = bindings[i].Secret
	}
	return bindings, nil
}

func secretEnvVarArg(args map[string]any, key string) (string, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be an environment variable name", key)
	}
	return strings.TrimSpace(value), nil
}

// secretStringListArg reads a string array in either shape it can arrive in:
// []string from Translate, []any after a JSON round trip through a persisted
// spec or a model call.
func secretStringListArg(args map[string]any, key string) ([]string, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return nil, nil
	}
	switch typed := raw.(type) {
	case []string:
		return append([]string(nil), typed...), nil
	case []any:
		out := make([]string, 0, len(typed))
		for i, entry := range typed {
			value, ok := entry.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d] must be a string", key, i)
			}
			out = append(out, value)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s must be a list of names", key)
	}
}

// DefaultSecretEnvVarName derives the injection name from the secret name when
// the caller omits one: uppercased, non-alphanumerics folded to underscores, a
// leading digit prefixed. An explicit env_var still wins when given.
func DefaultSecretEnvVarName(secretName string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(secretName) {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" || (name[0] >= '0' && name[0] <= '9') {
		name = "_" + name
	}
	return name
}

// ValidSecretEnvVarName keeps an injected name to something a shell can use.
// A name with a space or newline is either ignored by the shell or, worse,
// splits into a second variable.
func ValidSecretEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '_':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// specEdits reads the edits argument in either shape it can arrive in.
//
// A spec is a map[string]any that may have been through JSON, where a
// []map[string]any becomes a []any of map[string]any, so asserting one shape
// silently yields no edits and the tool appears to do nothing.
func specEdits(raw any) []map[string]any {
	switch typed := raw.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if pair, ok := entry.(map[string]any); ok {
				out = append(out, pair)
			}
		}
		return out
	default:
		return nil
	}
}

// ResultEvent fires when an operation completes.
// syncSeq numbers synchronous nested operations, so two of them cannot share an
// id and be reported or canceled as one.
var syncSeq atomic.Uint64

type ResultEvent struct {
	OpID       string
	Output     string
	OutputPath string
	Error      string
	Status     Status
	// SpecType is the operation type this result came from, so the runner can
	// budget output per tool rather than one cap for everything.
	SpecType string
	// Images are paths the operation wants attached to this result, for a read
	// that landed on an image file.
	Images []string
	// LinesAdded and LinesRemoved are the line-level effect of a file mutation.
	// They are counted from the before and after content the mutation already
	// held, so they cost nothing to produce, and they are carried separately
	// from Output because Output is prose for a human and these are numbers the
	// renderer formats. Zero for anything that did not change a file.
	LinesAdded   int `json:"lines_added,omitempty"`
	LinesRemoved int `json:"lines_removed,omitempty"`
	// WallTime is how long the tool call took, measured where the runner
	// executed it. Zero for a result that never reached a tool run (a cancel
	// or a manager-level refusal), which also keeps results persisted before
	// this field existed free of a stale line.
	WallTime time.Duration `json:"wall_time,omitempty"`
	// Redacted says the credential filter scrubbed a value out of Output
	// or Error. It is a warning signal, never a failure: the work stands,
	// edits are preserved, and nothing rolls back because of it.
	Redacted bool `json:"redacted,omitempty"`
}

// ToolRunner allows tools to be executed by the operation manager. RunTool
// returns the tool's wall time alongside its output so every result event can
// carry how long the call took.
type ToolRunner interface {
	RunTool(ctx context.Context, spec Spec) (string, time.Duration, error)
}

type ContextRunner interface {
	RunContext(ctx context.Context, spec Spec) (string, error)
}

type cancelEntry struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// LocalManager runs operations in goroutines within the current process.
type LocalManager struct {
	mu      sync.Mutex
	results chan ResultEvent
	cancels map[string]cancelEntry
	runner  ToolRunner
	slots   chan struct{}
	// queues are the sequential lanes, one channel each, and each drained by a
	// single goroutine so its operations run in arrival order.
	//
	// This was one mutex over every sequential operation in the process, which
	// cost twice. A single edit in a batch stopped the reads beside it, because
	// the runner marked the whole batch sequential; and order among the
	// sequential calls came from goroutine scheduling, so a browser pipeline
	// could run its click before its open.
	queues map[string]chan queuedOperation
	// readSeen remembers what each session has already read from a file so
	// an unchanged re-read returns a one-line stub. Nil until first use.
	readSeen *readSeenCache
}

// DefaultSequentialQueue is the lane a sequential tool runs on when it names
// none. Everything on it serialises against everything else on it, which is
// what the single mutex used to give.
const DefaultSequentialQueue = "default"

// queuedOperation carries what a lane needs: the operation, its cancellation,
// and the slot channel as it stood when the operation was queued.
type queuedOperation struct {
	ctx   context.Context
	op    Operation
	slots chan struct{}
}

func NewWithBuffer(runner ToolRunner, capacity int) *LocalManager {
	if capacity <= 0 {
		capacity = 1
	}
	m := &LocalManager{
		results: make(chan ResultEvent, capacity),
		cancels: make(map[string]cancelEntry),
		runner:  runner,
		queues:  make(map[string]chan queuedOperation),
	}
	return m
}

// New creates a LocalManager. If runner is nil, only built-in types (shell, read, write, glob) are supported.
func New(runner ToolRunner) *LocalManager {
	return NewWithBuffer(runner, 64)
}

// TaskTimeout is the maximum wall-clock duration for one child-agent call.
// The operation manager and task runner both use this value so a parent does
// not report an unknown result while the child is still allowed to run.
const TaskTimeout = 15 * time.Minute

// defaultRunnerTimeout bounds an in-process tool the manager does not know
// natively. It is generous because such a tool may start a browser or fetch a
// large resource. The coordinator does not impose a shorter outer deadline: it
// waits for the longest operation in the step, sized by SpecTimeout below, so
// this value is the one a caller actually waits out.
const defaultRunnerTimeout = 150 * time.Second

// defaultShellTimeout bounds one shell command.
//
// This was 60s, which is shorter than a cold `go build ./...` on this host and
// comparable to a full test suite, so ordinary long-horizon work was killed
// mid-command and reported as an operation failure indistinguishable from the
// command itself failing. The per-call `timeout` argument overrides it.
const defaultShellTimeout = 900 * time.Second

// maxShellTimeout caps what a tool call may ask for, so one bad argument cannot
// pin a run open for a day. The bash schema documents this ceiling.
const maxShellTimeout = 3600 * time.Second

// clampShellTimeout converts a requested timeout in seconds into a duration
// inside the allowed range.
// defaultWireTimeout bounds a network-backed tool that carries no timeout
// argument of its own.
const defaultWireTimeout = 30 * time.Second

// questionTimeout bounds one question waiting for a human to answer it. It is
// the manager's default rather than its own figure, so the two cannot drift:
// the waiter sizes its deadline from this while the manager waits on its own,
// and a pair that disagreed would cancel work the other was still running.
const questionTimeout = question.DefaultTimeout

func clampShellTimeout(seconds int) time.Duration {
	requested := time.Duration(seconds) * time.Second
	if requested > maxShellTimeout {
		return maxShellTimeout
	}
	return requested
}

// SpecTimeout is how long the manager lets a spec run before the context under
// which it runs expires.
//
// The executor and the caller that waits on it both read this, deliberately.
// The waiter sizes its deadline to the longest operation in the batch, and if
// the two disagreed the waiter would cancel work the manager was still running
// and report it as an unknown outcome, which reads exactly like a harness
// failure. One function, so a new operation type cannot be given a timeout in
// one place and left without one in the other.
func SpecTimeout(spec Spec) time.Duration {
	requested, _ := spec.Args["timeout"].(int)
	switch spec.Type {
	case "shell", "run_command_with_secret":
		// The secret command runs on the same shell primitive as bash, so it
		// gets the same clamp and the same default.
		if requested > 0 {
			return clampShellTimeout(requested)
		}
		return defaultShellTimeout
	case "subagent":
		return TaskTimeout
	case "question":
		return questionTimeout
	case "webfetch", "websearch", "goal":
		if requested > 0 {
			return time.Duration(requested) * time.Second
		}
		return defaultWireTimeout
	default:
		if requested > 0 {
			return time.Duration(requested) * time.Second
		}
		return defaultRunnerTimeout
	}
}

func (m *LocalManager) Results() <-chan ResultEvent {
	return m.results
}

func (m *LocalManager) SetConcurrencyLimit(limit int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		m.slots = nil
		return
	}
	m.slots = make(chan struct{}, limit)
}

func (m *LocalManager) CancelAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, entry := range m.cancels {
		entry.cancel(context.Canceled)
		delete(m.cancels, id)
	}
}

func (m *LocalManager) Cancel(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.cancels[id]; ok {
		entry.cancel(context.Canceled)
		delete(m.cancels, id)
	}
}

// Add dispatches an operation for execution and returns immediately.
func (m *LocalManager) Add(op Operation) {
	m.add(op)
}

func (m *LocalManager) AddSequential(op Operation, queue string) {
	name := strings.TrimSpace(queue)
	if name == "" {
		name = DefaultSequentialQueue
	}
	m.mu.Lock()
	if _, exists := m.cancels[op.ID]; exists {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	m.cancels[op.ID] = cancelEntry{ctx: ctx, cancel: cancel}
	pending := m.queues[name]
	if pending == nil {
		// The buffer is sized for a whole batch, so a runner enqueuing one
		// never waits on a lane that is about to start it. A batch larger
		// than this would block the sender until the lane drains, which is
		// safe: the lane needs no slot the sender is holding.
		pending = make(chan queuedOperation, 256)
		m.queues[name] = pending
		go m.drainLane(pending)
	}
	slots := m.slots
	m.mu.Unlock()
	pending <- queuedOperation{ctx: ctx, op: op, slots: slots}
}

// drainLane runs one lane's operations in arrival order, one at a time, each
// taking a slot of the shared concurrency budget while it runs.
//
// Order is the point, not just exclusion: a browser pipeline is several calls
// the model emitted as a sequence it expects honoured, and a mutex handed
// that to whichever goroutine got there first.
func (m *LocalManager) drainLane(pending chan queuedOperation) {
	for queued := range pending {
		if queued.slots != nil {
			queued.slots <- struct{}{}
			m.execute(queued.ctx, queued.op)
			<-queued.slots
			continue
		}
		m.execute(queued.ctx, queued.op)
	}
}

func (m *LocalManager) add(op Operation) {
	m.mu.Lock()
	if _, exists := m.cancels[op.ID]; exists {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	m.cancels[op.ID] = cancelEntry{ctx: ctx, cancel: cancel}
	slots := m.slots
	m.mu.Unlock()

	if slots != nil {
		slots <- struct{}{}
	}
	go func() {
		if slots != nil {
			defer func() { <-slots }()
		}
		m.execute(ctx, op)
	}()
}

// dispatch runs one operation to completion and returns its finalized result.
//
// Split out of execute so the asynchronous queue and a synchronous nested call
// travel the same path. Two copies of this switch would mean every new operation
// type had to be added twice, and the second one would drift until a script and
// a tool call disagreed about what an operation does.
func (m *LocalManager) dispatch(ctx context.Context, op Operation) ResultEvent {
	result := ResultEvent{OpID: op.ID, SpecType: op.Spec.Type}

	select {
	case <-ctx.Done():
		result.Status = StatusCanceled
		result.Error = "that was cancelled before it finished, so nothing was recorded"
	default:
	}

	select {
	case <-ctx.Done():
		result.Status = StatusCanceled
		result.Error = "that was cancelled before it finished, so nothing was recorded"
	default:
		switch op.Spec.Type {
		case "run_command_with_secret":
			// Read, inject into the child only, drop. The command's own output is
			// scrubbed below by the same redaction every other result goes through,
			// so `env` and `echo $VAR` cannot deliver the value into the model's
			// context.
			cmd, _ := op.Spec.Args["command"].(string)
			workDir, _ := op.Spec.Args["workdir"].(string)
			bindings, err := SecretBindingsFromArgs(op.Spec.Args)
			if err != nil {
				result.Error = err.Error()
				result.Status = StatusFailed
				break
			}
			// Resolve every credential before the command starts: a missing
			// or reserved name fails the whole call, never a half-injected
			// deployment that runs with some credentials and not others.
			childEnv := make([]string, 0, len(bindings))
			for _, binding := range bindings {
				value, resolveErr := resolveUsableSecret(binding.Secret)
				if resolveErr != nil {
					err = resolveErr
					break
				}
				childEnv = append(childEnv, binding.EnvVar+"="+value)
			}
			if err != nil {
				for i := range childEnv {
					childEnv[i] = ""
				}
				result.Error = err.Error()
				result.Status = StatusFailed
				break
			}
			workDir = operationPath(workDir, workDir)
			captureRmTargets(cmd, primitives.ShellStateCwd(op.StateKey, workDir), specSessionID(op))
			r, err := primitives.RunShellStateScopedWithHTTPHeaders(ctx, cmd, workDir, SpecTimeout(op.Spec),
				childEnv, op.StateKey, op.Scope)
			// Overwrite the entries so values are not left in a long-lived
			// slice while the rest of the operation finishes.
			for i := range childEnv {
				childEnv[i] = ""
			}
			result.Output = r.Content
			result.OutputPath = r.OutputPath
			if r.OutputPath != "" {
				if data, readErr := os.ReadFile(r.OutputPath); readErr == nil {
					_ = os.WriteFile(r.OutputPath, []byte(redact.SecretsInText(string(data))), 0o600)
				}
			}
			if err != nil {
				result.Error = err.Error()
				result.Output = shellFailureView(err.Error(), r.Content)
				result.Status = StatusFailed
			} else {
				result.Status = StatusCompleted
			}
		case "shell":
			cmd, _ := op.Spec.Args["command"].(string)
			workDir, _ := op.Spec.Args["workdir"].(string)
			captureRmTargets(cmd, primitives.ShellStateCwd(op.StateKey, workDir), specSessionID(op))
			r, err := primitives.RunShellStateScopedWithHTTPHeaders(ctx, cmd, workDir, SpecTimeout(op.Spec), nil, op.StateKey, op.Scope)
			result.Output = r.Content
			result.OutputPath = r.OutputPath
			if r.OutputPath != "" {
				if data, readErr := os.ReadFile(r.OutputPath); readErr == nil {
					_ = os.WriteFile(r.OutputPath, []byte(redact.SecretsInText(string(data))), 0o600)
				}
			}
			if err != nil {
				result.Error = err.Error()
				result.Output = shellFailureView(err.Error(), r.Content)
				result.Status = StatusFailed
			} else {
				result.Status = StatusCompleted
			}
		case "read":
			p, _ := op.Spec.Args["path"].(string)
			workDir, _ := op.Spec.Args["workdir"].(string)
			var guardErr error
			p, guardErr = guardedPath(p, workDir)
			if guardErr != nil {
				result.Error = guardErr.Error()
				result.Status = StatusFailed
				break
			}
			info, statErr := os.Stat(p)
			if statErr == nil && info.IsDir() {
				out, listErr := listDirectory(p)
				if listErr != nil {
					result.Error = listErr.Error()
					result.Status = StatusFailed
					break
				}
				result.Output = out
				result.Status = StatusCompleted
				break
			}
			// An image is attached, not transcribed.
			//
			// It used to fall through to the generic reader, which returns
			// string(bytes) and hands the model up to 5 MB of binary as text. A
			// 400 KB JPEG is around a hundred thousand tokens of mojibake, and it
			// silently consumes the context budget before the model sees anything
			// useful. The model is multimodal, so the bytes go over as an image.
			if mime, kind, ok := llm.MimeTypeForFile(p); ok && kind == llm.MediaTypeImage {
				attachment, err := llm.LoadMediaAttachment(p)
				if err != nil {
					result.Error = err.Error()
					result.Status = StatusFailed
					break
				}
				result.Images = []string{p}
				result.Output = fmt.Sprintf("%s attached as an image (%s, %s).", filepath.Base(p), mime, llm.HumanBytes(len(attachment.Data)))
				result.Status = StatusCompleted
				break
			}
			// An archive or office document is extracted, not transcribed.
			//
			// It used to fall through to the generic reader, which returns
			// string(bytes) and hands the model a zip or PDF as mojibake. A zip
			// is unpacked next to itself and listed with the member paths, so the
			// next read is obvious; PDF, DOCX and PPTX are converted to text.
			// Refusals name the gap (a scanned PDF needs OCR) rather than
			// succeeding empty, because empty would read as "says nothing".
			// Range arguments do not apply here: extraction is already capped,
			// and paging raw bytes of a zip would page the container, not the text.
			if _, ok := document.KindForPath(p); ok {
				summary, err := document.Summarize(p)
				if err != nil {
					result.Error = err.Error()
					result.Status = StatusFailed
					break
				}
				result.Output = summary
				result.Status = StatusCompleted
				break
			}
			// A file whose mtime and size are unchanged since the last read
			// of the same range returns a one-line stub instead of the
			// content again. Directories, images and documents are handled
			// above and never reach this.
			ranged, hasRange := readLineRange(op.Spec.Args, p)
			rangeKey := readSeenWholeKey
			if hasRange {
				rangeKey = fmt.Sprintf("%d+%d", ranged.Offset, ranged.Limit)
			}
			if statErr == nil {
				if stub, hit := m.seenReads().stubFor(op.StateKey, p, info, rangeKey, ranged, hasRange); hit {
					result.Output = stub
					result.Status = StatusCompleted
					break
				}
			}
			if hasRange {
				executeRangedRead(p, ranged.Offset, ranged.Limit, &result)
				if result.Status == StatusCompleted {
					recordFileStamp(p)
					if statErr == nil {
						m.seenReads().record(op.StateKey, p, info, rangeKey)
					}
				}
				break
			}
			r, err := primitives.ReadFile(p)
			result.Output = r.Content
			if err != nil {
				result.Error = err.Error()
				result.Status = StatusFailed
			} else {
				result.Status = StatusCompleted
				recordFileStamp(p)
				if statErr == nil {
					m.seenReads().record(op.StateKey, p, info, rangeKey)
				}
			}
		case "inspect":
			// One call that searches code and reads files together, standing in
			// for a bash grep/rg followed by a chain of reads. Every round trip
			// saved here is a request the agent does not spend re-deriving what
			// the search already told it.
			inspectWorkDir, _ := op.Spec.Args["workdir"].(string)
			result.Output = runInspect(op.Spec.Args, inspectWorkDir)
			result.Status = StatusCompleted
		case "batch_edit_file":
			// All or nothing. Every change is checked against the same starting
			// content first, so a set that half-matches cannot leave a file with
			// some of the intended changes and none of the report.
			p, _ := op.Spec.Args["path"].(string)
			workDir, _ := op.Spec.Args["workdir"].(string)
			// Multi-file form: one call, several files, all or nothing. Every
			// file is read and validated in memory first; a batch with any
			// failure writes nothing, and a write error restores the files
			// already written.
			if files := specBatchFiles(op.Spec.Args["files"]); len(files) > 0 {
				dryRun := !applyRequested(op.Spec.Args)
				type preparedEdit struct {
					path     string
					original string
					updated  string
					edits    int
					outcomes []editOutcome
				}
				var prepared []preparedEdit
				var report []string
				anyFailed := false
				for _, f := range files {
					fp := operationPath(f.path, workDir)
					original, readErr := os.ReadFile(fp)
					if readErr != nil {
						report = append(report, fmt.Sprintf("%s: %s", fp, readErr.Error()))
						anyFailed = true
						continue
					}
					updated, outcomes, ok := applyEdits(string(original), fp, f.edits)
					if !ok {
						report = append(report, batchFailureText(fp, len(f.edits), outcomes))
						anyFailed = true
						continue
					}
					prepared = append(prepared, preparedEdit{path: fp, original: string(original), updated: updated, edits: len(f.edits), outcomes: outcomes})
				}
				if anyFailed {
					result.Output = strings.Join(report, "\n")
					result.Error = "some of those files could not be edited, so nothing was written"
					result.Status = StatusFailed
					break
				}
				if dryRun {
					for _, pf := range prepared {
						report = append(report, fmt.Sprintf("%s: checked only, %d %s would work\n  %s", pf.path, pf.edits, plural(pf.edits, "edit", "edits"), renderEditOutcomes(pf.outcomes)))
					}
					result.Output = strings.Join(report, "\n")
					result.Status = StatusCompleted
					break
				}
				var written []preparedEdit
				var added, removed int
				writeFailed := false
				for _, pf := range prepared {
					writeErr := withMutationLock(pf.path, func() error {
						if err := checkFileStamp(pf.path); err != nil {
							return err
						}
						if d := filepath.Dir(pf.path); d != "" {
							if err := os.MkdirAll(d, 0o755); err != nil {
								return err
							}
						}
						captureForRollback(pf.path, specSessionID(op))
						return os.WriteFile(pf.path, []byte(pf.updated), 0o644)
					})
					if writeErr != nil {
						// Restore what already landed, newest first.
						for i := len(written) - 1; i >= 0; i-- {
							w := written[i]
							_ = withMutationLock(w.path, func() error {
								return os.WriteFile(w.path, []byte(w.original), 0o644)
							})
						}
						report = append(report, fmt.Sprintf("%s: %s", pf.path, writeErr.Error()))
						report = append(report, fmt.Sprintf("put %d file(s) back as they were", len(written)))
						writeFailed = true
						break
					}
					written = append(written, pf)
					recordFileStamp(pf.path)
					delta := countLineDelta(pf.original, pf.updated)
					added += delta.added
					removed += delta.removed
					report = append(report, fmt.Sprintf("%s: made %d %s", pf.path, pf.edits, plural(pf.edits, "edit", "edits")))
				}
				result.Output = strings.Join(report, "\n")
				result.LinesAdded, result.LinesRemoved = added, removed
				if writeFailed {
					result.Error = "a write failed, so the files already changed were put back"
					result.Status = StatusFailed
				} else {
					result.Status = StatusCompleted
				}
				break
			}
			var guardErr error
			p, guardErr = guardedPath(p, workDir)
			if guardErr != nil {
				result.Error = guardErr.Error()
				result.Status = StatusFailed
				break
			}
			edits := specEdits(op.Spec.Args["edits"])
			if len(edits) == 0 {
				result.Error = "there are no edits to make"
				result.Status = StatusFailed
				break
			}
			original, readErr := os.ReadFile(p)
			// The read is checked before the edits are resolved. A missing or
			// unreadable file leaves content empty, and validating against empty
			// content reports every edit as "not found" - a confident wrong answer
			// about why the change failed, which is the one thing these messages
			// must not do.
			if readErr != nil {
				result.Error = readErr.Error()
				result.Status = StatusFailed
				break
			}
			content := string(original)
			// Every edit is resolved against the untouched content, and every
			// failure is reported in one message.
			//
			// Reporting them together is the point. The previous version stopped at
			// the first, so a batch of five with two problems cost two round trips to
			// discover - which is what a batch exists to avoid.
			updated, outcomes, ok := applyEdits(content, p, edits)
			if !ok {
				result.Error = batchFailureText(p, len(edits), outcomes)
				result.Status = StatusFailed
				break
			}
			if !applyRequested(op.Spec.Args) {
				result.Output = fmt.Sprintf("Checked only: %d %s would work in %s. Nothing was written.\n  %s", len(edits), plural(len(edits), "change", "changes"), p, renderEditOutcomes(outcomes))
				result.Status = StatusCompleted
				break
			}
			err := withMutationLock(p, func() error {
				if err := checkFileStamp(p); err != nil {
					return err
				}
				if d := filepath.Dir(p); d != "" {
					if err := os.MkdirAll(d, 0o755); err != nil {
						return err
					}
				}
				captureForRollback(p, specSessionID(op))
				return os.WriteFile(p, []byte(updated), 0o644)
			})
			if err != nil {
				result.Error = err.Error()
				result.Status = StatusFailed
			} else {
				recordFileStamp(p)
				result.Output = fmt.Sprintf("Made %d %s to %s\n  %s", len(edits), plural(len(edits), "change", "changes"), p, renderEditOutcomes(outcomes))
				result.Status = StatusCompleted
				delta := countLineDelta(content, updated)
				result.LinesAdded, result.LinesRemoved = delta.added, delta.removed
			}
		case "write":
			p, _ := op.Spec.Args["path"].(string)
			workDir, _ := op.Spec.Args["workdir"].(string)
			var guardErr error
			p, guardErr = guardedPath(p, workDir)
			if guardErr != nil {
				result.Error = guardErr.Error()
				result.Status = StatusFailed
				break
			}
			c, _ := op.Spec.Args["content"].(string)
			mode, _ := op.Spec.Args["mode"].(string)
			// The previous content is read inside the lock, not before it, so the
			// delta describes the file this write actually replaced rather than
			// whatever was there when the call was queued. A missing file is the
			// normal case for a create and is not an error.
			var previous string
			err := withMutationLock(p, func() error {
				if err := checkFileStamp(p); err != nil {
					return err
				}
				if d := filepath.Dir(p); d != "" {
					if err := os.MkdirAll(d, 0o755); err != nil {
						return err
					}
				}
				if existing, readErr := os.ReadFile(p); readErr == nil {
					previous = string(existing)
				}
				captureForRollback(p, specSessionID(op))
				if mode == "append" {
					f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
					if err != nil {
						return err
					}
					if _, err := f.WriteString(c); err != nil {
						f.Close()
						return err
					}
					return f.Close()
				}
				return os.WriteFile(p, []byte(c), 0o644)
			})
			if err != nil {
				result.Error = err.Error()
				result.Status = StatusFailed
			} else {
				recordFileStamp(p)
				result.Status = StatusCompleted
				after := c
				result.Output = "Saved " + p
				if mode == "append" {
					after = previous + c
					result.Output = "Added to " + p
				}
				delta := countLineDelta(previous, after)
				result.LinesAdded, result.LinesRemoved = delta.added, delta.removed
			}
		case "edit_line", "edit":
			// "edit" is the type stored by sessions from before the tool was
			// renamed; both dispatch to the same work.
			p, _ := op.Spec.Args["path"].(string)
			workDir, _ := op.Spec.Args["workdir"].(string)
			var guardErr error
			p, guardErr = guardedPath(p, workDir)
			if guardErr != nil {
				result.Error = guardErr.Error()
				result.Status = StatusFailed
				break
			}
			oldText, _ := op.Spec.Args["old_text"].(string)
			newText, _ := op.Spec.Args["new_text"].(string)
			replaceAll, _ := op.Spec.Args["replace_all"].(bool)
			// Hoisted out of the lock because the line count is only known once
			// the edit has resolved, and the resolution happens inside it.
			var beforeContent, afterContent string
			err := withMutationLock(p, func() error {
				if err := checkFileStamp(p); err != nil {
					return err
				}
				if d := filepath.Dir(p); d != "" {
					if err := os.MkdirAll(d, 0o755); err != nil {
						return err
					}
				}
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				content := string(data)
				beforeContent = content
				var updated string
				if replaceAll {
					if !strings.Contains(content, oldText) {
						return fmt.Errorf("the exact text in old_text was not found in %s", editFileLabel(p))
					}
					updated = strings.ReplaceAll(content, oldText, newText)
				} else {
					match := locate(content, oldText)
					offset, reason := match.resolve(content, editFileLabel(p), oldText, occurrenceArg(op.Spec.Args))
					if reason != "" {
						return errors.New(reason)
					}
					// Cut at the resolved offset rather than Replace, so an explicit
					// occurrence replaces the one that was asked for instead of
					// whichever happens to be first.
					updated = content[:offset] + newText + content[offset+len(oldText):]
				}
				captureForRollback(p, specSessionID(op))
				if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
					return err
				}
				afterContent = updated
				return nil
			})
			if err != nil {
				result.Error = err.Error()
				result.Status = StatusFailed
			} else {
				recordFileStamp(p)
				result.Status = StatusCompleted
				result.Output = "edited " + p
				delta := countLineDelta(beforeContent, afterContent)
				result.LinesAdded, result.LinesRemoved = delta.added, delta.removed
			}
		case "todowrite":
			// The plan is carried by the goal record, so get_goal reads back what
			// todowrite writes: one record instead of a sidecar nothing ever read.
			planOutput, planErr := runTodoWrite(op.Spec.Args)
			if planErr != nil {
				result.Error = "I could not save that plan: " + planErr.Error()
				result.Status = StatusFailed
				break
			}
			result.Output = planOutput
			result.Status = StatusCompleted
		case "question":
			// Maps to soraacode tool/question.ts + question-manager poll with buttons
			ques, _ := op.Spec.Args["question"].(string)
			var opts []string
			if v, ok := op.Spec.Args["options"]; ok {
				switch arr := v.(type) {
				case []string:
					opts = arr
				case []any:
					for _, o := range arr {
						if s, ok := o.(string); ok {
							opts = append(opts, s)
						}
					}
				}
			}
			// The tool already decided this question was open-ended when it
			// offered no options, and that decision was being thrown away here:
			// the event carried neither flag, so a renderer could not tell an
			// open question from a choice, and every free-form question showed
			// only Yes and No with no way to type anything.
			freeForm, _ := op.Spec.Args["free_form"].(bool)
			header, _ := op.Spec.Args["header"].(string)
			if len(opts) == 0 && !freeForm {
				opts = []string{"Yes", "No"}
			}
			sessionID, _ := op.Spec.Args["session_id"].(string)
			if sessionID == "" {
				sessionID = "default"
			}
			requestID := op.ID
			answer, err := question.Default.CreateWithContext(ctx, sessionID, requestID, ques, opts, SpecTimeout(op.Spec), func() {
				event.Default.Publish(event.Event{Type: event.TypeQuestion, SessionID: sessionID, Data: map[string]any{
					"question": ques, "options": opts, "request_id": requestID,
					"free_form": freeForm, "header": header,
				}})
			})
			if err != nil {
				// Check if context cancelled
				select {
				case <-ctx.Done():
					result.Error = "that question was cancelled, so no answer was recorded"
				default:
					result.Error = err.Error()
				}
				result.Status = StatusFailed
			} else {
				result.Output = answer
				result.Status = StatusCompleted
			}
		case "webfetch", "websearch", "goal":
			if m.runner != nil {
				// SpecTimeout covers both shapes here: the 30s default when no
				// timeout argument was sent, and the requested value when one was.
				tctx, tcancel := context.WithTimeout(ctx, SpecTimeout(op.Spec))
				defer tcancel()
				out, took, err := m.runner.RunTool(tctx, op.Spec)
				result.Output = out
				result.WallTime = took
				if err != nil {
					result.Error = err.Error()
					result.Status = StatusFailed
				} else {
					result.Status = StatusCompleted
				}
			} else {
				result.Error = "that tool is not available here: " + op.Spec.Type
				result.Status = StatusFailed
			}
		default:
			// A tool that executes in process is dispatched through the
			// configured runner. This used to be a hardcoded list of type names,
			// which meant a new in-process tool was rejected with "unknown
			// operation type" until the executor was also edited. Anything the
			// manager does not handle natively is the runner's business.
			if m.runner != nil {
				tctx, tcancel := context.WithTimeout(ctx, SpecTimeout(op.Spec))
				defer tcancel()
				out, took, err := m.runner.RunTool(tctx, op.Spec)
				result.Output = out
				result.WallTime = took
				if err != nil {
					result.Error = err.Error()
					result.Status = StatusFailed
				} else {
					result.Status = StatusCompleted
				}
			} else {
				result.Error = "I do not know how to run that here: " + op.Spec.Type
				result.Status = StatusFailed
			}
		}
	}

	if ctx.Err() != nil && result.Status == StatusFailed {
		result.Status = StatusCanceled
		result.Error = "that was cancelled or timed out, so it is unclear whether it took effect. Check before trying again."
	}

	// Scrub secrets from results before persistence. Record that it
	// happened: the runner warns and notifies instead of treating the
	// redaction as a failure or rolling edits back over it.
	if scrubbed := redact.SecretsInText(result.Output); scrubbed != result.Output {
		result.Output = scrubbed
		result.Redacted = true
	}
	if scrubbed := redact.SecretsInText(result.Error); scrubbed != result.Error {
		result.Error = scrubbed
		result.Redacted = true
	}

	return result
}

func (m *LocalManager) execute(ctx context.Context, op Operation) {
	result := m.dispatch(ctx, op)

	m.mu.Lock()
	if entry, ok := m.cancels[op.ID]; ok && entry.ctx == ctx {
		delete(m.cancels, op.ID)
	}
	m.mu.Unlock()

	select {
	case m.results <- result:
	case <-time.After(5 * time.Second):
	}
}

// RunSync runs one operation inline and returns what it produced.
//
// It exists so a script can call the other tools: those calls have to finish
// before the script can use them. It deliberately does not take a slot from the
// concurrency limit. The operation that owns the script already holds one, so a
// nested acquire deadlocks the moment the limit is one, and the fan-out a script
// is for is collapsed by the script rather than run wide here.
func (m *LocalManager) RunSync(ctx context.Context, spec Spec) (string, error) {
	result := m.dispatch(ctx, Operation{ID: "sync-" + strconv.FormatUint(syncSeq.Add(1), 10), Spec: spec})
	if result.Status == StatusCompleted {
		return result.Output, nil
	}
	if result.Error != "" {
		return "", errors.New(result.Error)
	}
	return "", fmt.Errorf("that step did not finish")
}

func operationPath(path, workDir string) string {
	if path == "" {
		path = "."
	}
	if filepath.IsAbs(path) || workDir == "" {
		return path
	}
	return filepath.Join(workDir, path)
}

// guardedPath confines a file-tool path to the allowed roots with symlink
// resolution and credential-store denial. Bash remains the owner-approved
// route outside the roots; file tools never are.
func guardedPath(path, workDir string) (string, error) {
	return pathguard.Resolve(path, workDir)
}

// applyRequested reports whether a batch should write. The default is yes; only
// an explicit apply:false turns the call into a dry run.
func applyRequested(args map[string]any) bool {
	if v, ok := args["apply"].(bool); ok {
		return v
	}
	return true
}

func todoStoreDir() (string, error) {
	// Session state lives outside the source tree, pinned by
	// CERAA_SESSION_FILE in production. The fallback is for shell use.
	if dir := envs.Get("SESSION_FILE"); dir != "" {
		return dir, nil
	}
	return "sessions", nil
}

func newTodoStore(dir string) (*todo.Store, error) {
	return todo.New(dir)
}

// runTodoWrite stores the plan on the goal record and returns it rendered.
// A save error is returned rather than swallowed: reporting a plan as written
// when it was not is worse than failing, because the model keeps working from a
// plan that was never stored.
func runTodoWrite(args map[string]any) (string, error) {
	// The plan rides the session's goal record, the same one create_goal and
	// get_goal read (the runner stamps session_id onto every tool call). A
	// plan written in one session can no longer overwrite another session's
	// plan.
	todos, err := goal.ParseTodos(args["todos"])
	if err != nil {
		return "", err
	}
	dir, err := todoStoreDir()
	if err != nil {
		return "", err
	}
	store, err := newTodoStore(dir)
	if err != nil {
		return "", err
	}
	sessionID, _ := args["session_id"].(string)
	if err := store.Save(goal.SessionKey(sessionID), todos); err != nil {
		return "", err
	}
	return goal.Render(todos), nil
}

// listDirectory renders a directory read as a compact one-level tree instead
// of a flat name list.
//
// The old shape printed every entry in order and said nothing about them, so a
// directory read answered "what is here" with a wall of names and taught the
// model nothing it did not already need a second find or ls to learn; on a
// repo root that second call walked .git/objects. The tree answers in one
// turn what a directory read is actually for: which subdirs exist, which
// files exist and which of them were touched lately.
//
// .git and node_modules are hidden by default. An object store and a package
// tree are noise in every listing they appear in, and hiding them by default
// is what keeps a repo-root read from inviting the find that drowns in them.
func listDirectory(path string) (string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return "", err
	}
	var dirs, files []os.DirEntry
	for _, e := range entries {
		switch e.Name() {
		case ".git", "node_modules":
			continue
		}
		if e.IsDir() {
			dirs = append(dirs, e)
		} else {
			files = append(files, e)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Directory %s, one level (.git and node_modules hidden):\n", path)
	if len(dirs) > 0 {
		names := make([]string, 0, len(dirs))
		for _, d := range dirs {
			names = append(names, d.Name()+"/")
		}
		fmt.Fprintf(&b, "\ndirs (%d): %s\nread a subdirectory to descend another level\n", len(dirs), strings.Join(names, "  "))
	}
	// Files newest first, capped: in a working repo the entry the reader wants
	// is the one recently touched, and a 400-entry listing is the flat wall
	// this shape exists to replace.
	sort.Slice(files, func(i, j int) bool {
		ti, tj := entryModTime(files[i]), entryModTime(files[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return files[i].Name() < files[j].Name()
	})
	const fileCap = 60
	shown := files
	if len(shown) > fileCap {
		shown = shown[:fileCap]
	}
	if len(shown) > 0 {
		fmt.Fprintf(&b, "\nfiles (%d, newest first):\n", len(files))
		for _, f := range shown {
			fmt.Fprintf(&b, "  %s\n", f.Name())
		}
		if rest := len(files) - len(shown); rest > 0 {
			fmt.Fprintf(&b, "  ... %d more\n", rest)
		}
	}
	// Docs and project entry files with their ages. The model does not need
	// every .md at once, it needs to know which one is current, so the ages
	// are the content here.
	var docs []string
	for _, f := range files {
		if isDocOrEntry(f.Name()) {
			docs = append(docs, fmt.Sprintf("%s (%s)", f.Name(), relativeAge(entryModTime(f))))
			if len(docs) == 8 {
				break
			}
		}
	}
	if len(docs) > 0 {
		b.WriteString("\ndocs and entry files, newest first:\n")
		for _, d := range docs {
			fmt.Fprintf(&b, "  %s\n", d)
		}
	}
	return b.String(), nil
}

// entryModTime falls back to zero when the stat fails, which relativeAge
// reports as unknown rather than as ancient.
func entryModTime(e os.DirEntry) time.Time {
	info, err := e.Info()
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func relativeAge(t time.Time) string {
	if t.IsZero() {
		return "age unknown"
	}
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dw ago", int(d.Hours()/(24*7)))
	}
}

var docAndEntryNames = map[string]bool{
	"README.md": true, "AGENTS.md": true, "CLAUDE.md": true, "SKILL.md": true,
	"Makefile": true, "go.mod": true, "package.json": true, "Cargo.toml": true,
	"pyproject.toml": true, "LICENSE": true,
}

func isDocOrEntry(name string) bool {
	return docAndEntryNames[name] || strings.HasSuffix(name, ".md")
}

// readLineRange is the requested line window, and whether one was asked for at
// all. Absent is not the same as zero: a read with no range takes the whole file,
// which is what it has always done.
type readRange struct {
	Offset int
	Limit  int
}

func readLineRange(args map[string]any, _ string) (readRange, bool) {
	offset, hasOffset := args["offset"].(int)
	limit, hasLimit := args["limit"].(int)
	if !hasOffset && !hasLimit {
		return readRange{}, false
	}
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 {
		// A range with no count runs to the end of the file, which is what
		// "from line 300" means and is the useful reading of it.
		limit = 0
	}
	return readRange{Offset: offset, Limit: limit}, true
}

// executeRangedRead returns part of a file, counted in lines.
//
// This exists because the alternative was worse. A real session that needed three
// specific regions of a 21,536-byte file reached for `sed -n`, and a real session
// that could not see the top of a trimmed file reached for `sed -n` on the
// offloaded copy. Both went through bash, both spent a round trip, and both
// returned whatever the shell tool's own cap allowed, which is smaller than this
// one. A range expressed on the read tool costs no extra call and gets the read
// cap.
//
// The header names the range and the file's length, so a partial read is honest
// about being partial and the model can ask for the next window instead of
// assuming it reached the end.
// splitLines splits into lines the way an editor and `wc -l` count them.
//
// strings.Split alone reports one extra line for any file ending in a newline,
// because the trailing newline leaves a final empty element. That is not cosmetic
// here: a range reading the last line of a file would return an empty string, and
// the model reads that as a blank line rather than as having asked one line too
// far. It would also put the file length in every range header one over.
func splitLines(content string) []string {
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func executeRangedRead(path string, offset, limit int, result *ResultEvent) {
	data, err := os.ReadFile(path)
	if err != nil {
		result.Error = err.Error()
		result.Status = StatusFailed
		return
	}
	lines := splitLines(string(data))
	total := len(lines)
	if offset > total {
		result.Error = fmt.Sprintf("%s has %d lines, so offset %d is past the end", filepath.Base(path), total, offset)
		result.Status = StatusFailed
		return
	}
	end := total
	if limit > 0 && offset+limit-1 < total {
		end = offset + limit - 1
	}
	window := strings.Join(lines[offset-1:end], "\n")
	header := fmt.Sprintf("%s lines %d-%d of %d", filepath.Base(path), offset, end, total)
	if end < total {
		header += fmt.Sprintf(" (more below: ask for offset %d)", end+1)
	}
	if offset > 1 {
		header += fmt.Sprintf(" (lines 1-%d above)", offset-1)
	}
	result.Output = header + "\n" + window
	result.Status = StatusCompleted
}

// specBatchFiles reads the multi-file form of batch_edit_file, tolerating both
// the translated shape and the shape a JSON round trip produces.
type batchFileEdits struct {
	path  string
	edits []map[string]any
}

func specBatchFiles(raw any) []batchFileEdits {
	var entries []map[string]any
	switch typed := raw.(type) {
	case []map[string]any:
		entries = typed
	case []any:
		entries = make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if call, ok := entry.(map[string]any); ok {
				entries = append(entries, call)
			}
		}
	default:
		return nil
	}
	out := make([]batchFileEdits, 0, len(entries))
	for _, entry := range entries {
		p, _ := entry["path"].(string)
		if p == "" {
			continue
		}
		out = append(out, batchFileEdits{path: p, edits: specEdits(entry["edits"])})
	}
	return out
}

// specSessionID reads the harness-stamped session id off a tool spec,
// the provenance snapshot captures carry for cascade delete.
func specSessionID(op Operation) string {
	id, _ := op.Spec.Args["session_id"].(string)
	return id
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
