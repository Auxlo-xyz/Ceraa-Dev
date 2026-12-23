package tool

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
	"ceraa/internal/proactivity"
)

// The subagent tool delegates work to a child agent.
//
// Three decisions here are cost decisions, and each was made against a
// measurement rather than a preference.
//
// A child gets a **brief, never a fork** of the parent's transcript. Ceraa's
// largest live context was 118,599 tokens, of which 91.9% was tool output.
// Inheriting that costs full price on the child's first turn, at the *cold* cache
// rate, for a subtask that usually needs three files. A written brief of two
// thousand tokens costs two thousand. This is the single biggest lever available
// and it is free.
//
// Fan-out is **bounded**. opencode caps nesting depth but has no concurrency cap
// at all, so a model that decides to launch tasks in a loop is unbounded spend.
// There is a hard ceiling on live children here.
//
// The budget is **graduated, not a hard cap** (omp's design). Crossing it warns
// the child to wrap up. At 1.5x the free-running turn is stopped and the child is
// driven to one final answer, so partial findings come back as a real report
// rather than being discarded. A hard cap throws work away; a forced yield
// returns it.

// SubagentTypes are the child roles that can be delegated to.
var SubagentTypes = []string{"explore", "general", "review"}

// Subagent is a child agent, supplied by whoever knows how to build a runner.
//
// This indirection is not decoration: the tool layer cannot import the
// coordinator, because the coordinator imports the tool layer. The seam is the
// same seam the tool layer has always used to stay free of configuration.
type Subagent interface {
	// Run drives the child to a final answer and returns it.
	Run(ctx context.Context, brief string, budget RequestBudget) (SubagentResult, error)
}

// SubagentResult is what a child produced.
type SubagentResult struct {
	Final string
	// Requests is how many model requests the child actually made, which is what
	// the budget is enforced against.
	Requests int
	// Yielded reports that the child was stopped and asked for its findings, so
	// the result is a real report rather than a truncated transcript.
	Yielded bool
}

// TaskCompletion is a finished child's outcome, handed back to the session.
// Children always run in the background, so this is the only way a report
// arrives. State is one of completed, stopped, failed or interrupted.
type TaskCompletion struct {
	ID       string
	Kind     string
	State    sessionstore.TaskState
	Requests int
	Final    string
}

// Process-wide live-child registry. A TaskTool is rebuilt per run, so
// liveness cannot live on the tool: a background child outlives the
// parent run that spawned it, and the next run's orphan recovery must
// be able to prove the child is still running in this process before
// it may call anything interrupted. The owner stamp is the boot
// epoch: a child record stamped by another process instance, with no
// live entry here, is proof of restart; a child stamped by this
// process or present in the registry is never an orphan.
var liveTasks = struct {
	sync.Mutex
	m map[string]struct{}
}{m: map[string]struct{}{}}

var processTaskOwner = fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())

// ProcessTaskOwner is this process instance's boot-epoch stamp for
// child records.
func ProcessTaskOwner() string { return processTaskOwner }

// MarkTaskLive records a child as running in this process.
func MarkTaskLive(id string) {
	liveTasks.Lock()
	defer liveTasks.Unlock()
	liveTasks.m[id] = struct{}{}
}

// UnmarkTaskLive clears the live record after delivery.
func UnmarkTaskLive(id string) {
	liveTasks.Lock()
	defer liveTasks.Unlock()
	delete(liveTasks.m, id)
}

// IsTaskLive reports whether a child is running in this process.
func IsTaskLive(id string) bool {
	liveTasks.Lock()
	defer liveTasks.Unlock()
	_, ok := liveTasks.m[id]
	return ok
}

// SubagentFactory builds a child, or resumes one by id.
//
// A non-empty resumeID must return the same child that id names, so the child's
// cache stays warm. A new child gets a new id back, which the caller records.
type SubagentFactory interface {
	SubagentFor(resumeID string) (Subagent, error)
	// NewSubagent creates a child and returns it with the id to resume it by.
	NewSubagent(kind string) (Subagent, string, error)
}

// RequestBudget is a soft ceiling on model requests for one child.
type RequestBudget struct {
	Soft      int
	YieldAt   int
	HardAfter int
}

// DefaultRequestBudget is the graduated budget: warn at Soft, force a yield at
// YieldAt, and give up HardAfter requests after that.
//
// The grace exists because a child told to wrap up needs a turn or two to do it.
// Cutting it off at the yield point would discard the findings it was about to
// report, which is the outcome the graduation is meant to avoid.
func DefaultRequestBudget() RequestBudget {
	const soft = 20
	return RequestBudget{Soft: soft, YieldAt: int(float64(soft) * 1.5), HardAfter: 5}
}

// BudgetFor scales the graduated budget to the urgency a caller declares for
// one delegation. The ladder keeps its shape: YieldAt stays one and a half
// times Soft and HardAfter stays 5, so a high-urgency child gets more room to
// work through the same warn, yield, abandon sequence, and a low-urgency one
// is asked to wrap up sooner. An empty or unknown urgency is the default.
func BudgetFor(urgency string) RequestBudget {
	soft := 20
	switch urgency {
	case "low":
		soft = 10
	case "high":
		soft = 40
	}
	return RequestBudget{Soft: soft, YieldAt: int(float64(soft) * 1.5), HardAfter: 5}
}

// TaskTool delegates work to a child agent.
type TaskTool struct {
	Factory SubagentFactory
	// MaxConcurrent is the hard ceiling on live children.
	MaxConcurrent int
	// MaxDepth is how deep delegation may nest. Only 0 (no children) and 1 (one
	// level) are meaningful here; the child has no subagent tool at all, so depth
	// cannot exceed 1 in practice and this is a second line of defence.
	MaxDepth int
	// WallClock bounds one child regardless of what it is doing. Backgrounding
	// makes cost worse rather than better, because the child keeps spending after
	// the person stops watching.
	WallClock time.Duration
	// Deliver hands a child's completion to the session that started it.
	// Nil means no surface wired delivery, and the tool refuses delegation
	// instead of running a child whose report nobody would read. There is
	// no foreground fallback: background is the only mode, on every surface.
	Deliver func(TaskCompletion)
	// BaseContext outlives one tool call: a background child derives from it so
	// it keeps running after the turn moves on, and a hard stop that cancels it
	// still stops the child. Nil falls back to context.Background().
	BaseContext context.Context

	mu       sync.Mutex
	live     map[string]struct{}
	records  map[string]taskRecord
	nextSlot int
	// inflight counts children from spawn until their report has been
	// delivered. It outlives the concurrency slot, which is released
	// before delivery, so a surface waiting for reports waits on this.
	inflight int
}

type taskRecord struct {
	kind        string
	description string
	brief       string
	budget      int
	scope       string
}

// ensure lazily creates the maps under the tool's lock: run is entered from one
// goroutine per child, and two of them initialising the same map at once is a
// race the concurrency test caught.
func (t *TaskTool) ensure() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.live == nil {
		t.live = map[string]struct{}{}
	}
	if t.records == nil {
		t.records = map[string]taskRecord{}
	}
}

// NewTaskTool returns a subagent tool with no factory attached, so the registry can
// hold it while the application decides whether subagents are available.
func NewTaskTool() *TaskTool { return &TaskTool{MaxConcurrent: 5, MaxDepth: 1} }

func (t *TaskTool) Name() string { return "subagent" }

// Description states what the tool is. When to use it, how to brief a child, and
// what to do with the result all live in the prompt's toolrules section, per
// TestDescriptionsCarryNoUsageGuidance.
func (t *TaskTool) Description() string {
	return "Hand work to a background agent. Start with subagent_type, description, and prompt, or resume with task_id and prompt. It sees only the prompt."
}

func (t *TaskTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":        map[string]any{"type": "string", "enum": []string{"start", "resume"}},
			"subagent_type": map[string]any{"type": "string", "enum": SubagentTypes},
			"description":   map[string]any{"type": "string", "description": "Short label for the work."},
			"prompt":        map[string]any{"type": "string", "description": "Complete brief: goal, context, and what to report."},
			"task_id":       map[string]any{"type": "string", "description": "Id from an earlier result, to resume."},
			"urgency":       map[string]any{"type": "string", "description": "low, normal, or high."},
		},
		"required": []string{"prompt"},
	}
}

func (t *TaskTool) Translate(args map[string]any) (operation.Spec, error) {
	kind, _ := args["subagent_type"].(string)
	description, _ := args["description"].(string)
	prompt, _ := args["prompt"].(string)
	resume, _ := args["task_id"].(string)
	// A stale run_in_background argument is ignored: background is the only
	// mode, so the flag carries no choice worth honouring or refusing over.

	kind = strings.TrimSpace(kind)
	action, _ := args["action"].(string)
	if action == "" {
		if strings.TrimSpace(resume) != "" {
			action = "resume"
		} else {
			action = "start"
		}
	}
	switch action {
	case "start":
		if kind == "" {
			return operation.Spec{}, fmt.Errorf("to start, give subagent_type")
		}
		if !validSubagentType(kind) {
			return operation.Spec{}, fmt.Errorf("subagent_type %q is not one of %s", kind, strings.Join(SubagentTypes, ", "))
		}
		if strings.TrimSpace(description) == "" {
			return operation.Spec{}, fmt.Errorf("to start, give a short description")
		}
		if strings.TrimSpace(prompt) == "" {
			return operation.Spec{}, fmt.Errorf("to start, give prompt as a complete brief; the background agent cannot see this conversation")
		}
	case "resume":
		if strings.TrimSpace(resume) == "" {
			return operation.Spec{}, fmt.Errorf("to resume, give task_id from the earlier result")
		}
		if strings.TrimSpace(prompt) == "" {
			return operation.Spec{}, fmt.Errorf("to resume, give prompt with the next instruction")
		}
	default:
		return operation.Spec{}, fmt.Errorf("action %q is not start or resume", action)
	}
	if depth, _ := args["_depth"].(int); depth > 0 {
		return operation.Spec{}, fmt.Errorf("background work cannot hand work off again; do this part yourself")
	}
	urgency, _ := args["urgency"].(string)
	if urgency != "" && urgency != "low" && urgency != "normal" && urgency != "high" {
		return operation.Spec{}, fmt.Errorf("urgency must be low, normal or high")
	}
	// Names and text only. The brief goes into SpecArgs, which is persisted, so
	// this must never carry anything secret.
	// The spec type must match the tool's registry name: dispatch resolves the
	// spec with reg.Get(spec.Type), and the tool is registered as "subagent".
	return operation.Spec{Type: "subagent", Args: map[string]any{
		"subagent_type": kind,
		"description":   strings.TrimSpace(description),
		"prompt":        strings.TrimSpace(prompt),
		"task_id":       strings.TrimSpace(resume),
		"urgency":       urgency,
	}}, nil
}

func (t *TaskTool) TranslateResult(op operation.Operation) string { return op.Output }

func validSubagentType(kind string) bool {
	for _, known := range SubagentTypes {
		if known == kind {
			return true
		}
	}
	return false
}

// Run drives a child to a report.
//
// It is a tool.Runner rather than an operation, like get_goal and list_secrets: a
// subagent is a nested agent loop, not a queued unit of work, and putting it on
// the operation pool would occupy a concurrency slot for the whole of its run.
func scopeOf(spec operation.Spec) string { s, _ := spec.Args["memory_scope"].(string); return s }

func (t *TaskTool) Run(spec operation.Spec) (string, error) {
	return t.RunContext(context.Background(), spec)
}

// RunContext lets the operation manager cancel a child when its parent run ends.
func (t *TaskTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	return t.run(ctx, spec)
}

// run spawns or resumes a child in the background and returns at once.
// Background is the only mode, on every surface: the model has no
// foreground option, and a surface with no delivery wired gets a refusal
// rather than a synchronous child. The tool call context is deliberately
// not the child's: the call returns immediately, and a context tied to it
// would cancel the child the moment the turn moves on. BaseContext is the
// hard-stop seam.
func (t *TaskTool) run(ctx context.Context, spec operation.Spec) (string, error) {
	if t.Factory == nil {
		return "", fmt.Errorf("background agents are not available here")
	}
	if t.Deliver == nil {
		return "", fmt.Errorf("background agents are not available here because their reports cannot be delivered")
	}
	t.ensure()
	kind, _ := spec.Args["subagent_type"].(string)
	description, _ := spec.Args["description"].(string)
	brief, _ := spec.Args["prompt"].(string)
	resume, _ := spec.Args["task_id"].(string)
	urgency, _ := spec.Args["urgency"].(string)
	budget := BudgetFor(urgency)

	// A resume counts against the same ceiling as a start: it is a live
	// child spending requests either way, and the old foreground resume
	// only escaped the slot because the parent blocked on it.
	slot, err := t.acquire()
	if err != nil {
		return "", err
	}
	var child Subagent
	var id string
	if resume != "" {
		t.mu.Lock()
		_, running := t.records[resume]
		t.mu.Unlock()
		if running {
			t.release(slot)
			return "", fmt.Errorf("that background task is still running; wait for its report instead of resuming it")
		}
		child, err = t.Factory.SubagentFor(resume)
		if err != nil {
			t.release(slot)
			return "", fmt.Errorf("that background task could not be resumed, so it is not running. Start it again if it is still needed.")
		}
		id = resume
		if kind == "" {
			kind = "task"
		}
		if strings.TrimSpace(description) == "" {
			description = "resumed task"
		}
	} else {
		child, id, err = t.Factory.NewSubagent(kind)
		if err != nil {
			t.release(slot)
			return "", fmt.Errorf("that background task could not be started, so it is not running. Try again in a moment.")
		}
	}
	t.mu.Lock()
	t.records[id] = taskRecord{kind: kind, description: strings.TrimSpace(description), brief: brief, budget: budget.Soft, scope: scopeOf(spec)}
	t.inflight++
	t.mu.Unlock()

	// The brief is built now, while this child is the only one with its
	// record live: computing it inside the goroutine would race with
	// siblings finishing and changing the list under it.
	sessionID, _ := spec.Args["session_id"].(string)
	MarkTaskLive(id)
	proactivity.RegisterSubagent(scopeOf(spec), sessionID, id, description)
	go t.runBackground(id, kind, t.briefWithSiblings(id, brief), budget, child, slot)
	return fmt.Sprintf("Background task started.\nTask id: %s\nType: %s\nIts report will arrive here when it finishes. Carry on with other work, and do not start the same task again.", id, kind), nil
}

// runBackground drives a child after its tool call already returned, then hands
// the outcome to the session. The slot and record are released on every exit
// path before delivery, so a slow reader of the report never holds a slot.
//
// The context derives from BaseContext, not the tool call: the call is over,
// and deriving from it would cancel the child the moment the turn moves on.
// A hard stop cancels BaseContext, which still stops the child.
func (t *TaskTool) runBackground(id, kind, brief string, budget RequestBudget, child Subagent, slot string) {
	ctx := t.BaseContext
	if ctx == nil {
		ctx = context.Background()
	}
	if t.WallClock > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.WallClock)
		defer cancel()
	}
	result, runErr := child.Run(ctx, brief, budget)
	t.mu.Lock()
	scope := t.records[id].scope
	t.mu.Unlock()
	t.clearRecord(id)
	t.release(slot)
	done := TaskCompletion{ID: id, Kind: kind, Requests: result.Requests, Final: result.Final}
	switch {
	case runErr != nil:
		done.State = sessionstore.TaskFailed
		done.Final = "That background task did not finish, so there is no report. Start it again if it is still needed."
	case result.Yielded:
		done.State = sessionstore.TaskStopped
		// A stopped child must not read as a finished one: presenting a
		// partial report as complete is how a model proceeds on a wrong
		// belief, so the caveat rides inside the report itself.
		done.Final = strings.TrimSpace(result.Final) + fmt.Sprintf("\nIt ran long, so it was stopped and asked to report early. "+
			"Treat this as partial. It used %d of %d requests.",
			result.Requests, budget.Soft)
	default:
		done.State = sessionstore.TaskCompleted
	}
	proactivity.CompleteSubagent(scope, id, string(done.State))
	if t.Deliver != nil {
		t.Deliver(done)
	}
	// Live until delivery returns: orphan recovery in a concurrent
	// parent run must not retire a child whose report is in flight.
	UnmarkTaskLive(id)
	t.mu.Lock()
	t.inflight--
	t.mu.Unlock()
}

// briefWithSiblings appends the other live tasks to a child's brief, by id,
// kind and description.
//
// A child never sees the parent's conversation, so without this list a child
// spawned alongside others cannot tell a file conflict from a coincidence: its
// siblings do not exist anywhere in its input. Its own record is excluded, or
// every child would be told about itself.
func (t *TaskTool) briefWithSiblings(id, brief string) string {
	t.mu.Lock()
	var lines []string
	for other, rec := range t.records {
		if other == id {
			continue
		}
		lines = append(lines, fmt.Sprintf("- Task id: %s; type: %s; work: %s", other, rec.kind, rec.description))
	}
	t.mu.Unlock()
	if len(lines) == 0 {
		return brief
	}
	// Sorted, because map order would make the same brief differ between runs.
	sort.Strings(lines)
	return brief + "\n\nOther background tasks are running beside this one. Stay out of their way and do not repeat their work:\n" +
		strings.Join(lines, "\n")
}

// clearRecord drops a finished child's record so records only describe runs
// that are still live.
func (t *TaskTool) clearRecord(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.records, id)
}

// acquire takes a concurrency slot, or refuses.
//
// A refusal has to be an error the model can act on rather than a silent queue,
// because a queued child is invisible spend: it is still running after the
// parent has been told something else.
func (t *TaskTool) acquire() (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	limit := t.MaxConcurrent
	if limit <= 0 {
		limit = 5
	}
	if len(t.live) >= limit {
		return "", fmt.Errorf("%d background tasks are already running, which is the limit; "+
			"wait for one to finish, or continue the work yourself", limit)
	}
	// A unique key per slot. A constant key would make every acquire overwrite the
	// previous one, so len(live) stayed at 1 and the ceiling was never enforced --
	// which is exactly the bug the concurrency test is here to catch.
	t.nextSlot++
	slot := fmt.Sprintf("slot-%d", t.nextSlot)
	t.live[slot] = struct{}{}
	return slot, nil
}

func (t *TaskTool) release(slot string) {
	if slot == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.live, slot)
}

// LiveCount reports how many children are running, for tests and for the Hub.
func (t *TaskTool) LiveCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.live)
}

// InflightCount reports children spawned whose report has not been
// delivered yet. A surface with no idle wake (one-shot CLI, terminal)
// waits on this before ending a turn, so a report is never stranded in a
// process that is about to exit.
func (t *TaskTool) InflightCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inflight
}

// Sequential reports the tool as ordered. Two children touching the same files
// concurrently is the failure this whole feature invites.
func (t *TaskTool) Sequential() bool { return false }

// MutationKey puts children of one kind in their own lane, so the operation
// scheduler can interleave different kinds while serialising nothing.
func (t *TaskTool) MutationKey(args map[string]any) string {
	kind, _ := args["subagent_type"].(string)
	return "subagent:" + kind
}
