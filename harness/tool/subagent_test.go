package tool

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"ceraa/harness/operation"
)

// stubSubagent reports whatever the test tells it to.
type stubSubagent struct {
	mu       sync.Mutex
	requests int
	final    string
	err      error
	block    chan struct{}
	briefs   []string
}

func (s *stubSubagent) Run(ctx context.Context, brief string, budget RequestBudget) (SubagentResult, error) {
	// Recorded before blocking, so a test can read what a child was handed while
	// the child is still running.
	s.mu.Lock()
	s.briefs = append(s.briefs, brief)
	s.mu.Unlock()
	if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return SubagentResult{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return SubagentResult{}, s.err
	}
	return SubagentResult{Final: s.final, Requests: s.requests, Yielded: s.requests >= budget.YieldAt}, nil
}

func (s *stubSubagent) seenBriefs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.briefs...)
}

// stubFactory hands out stubSubagents and records the ids it issues.
type stubFactory struct {
	mu       sync.Mutex
	issued   int
	byID     map[string]*stubSubagent
	next     *stubSubagent
	failNext error
}

func newStubFactory() *stubFactory {
	return &stubFactory{byID: map[string]*stubSubagent{}}
}

func (f *stubFactory) SubagentFor(id string) (Subagent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	child, ok := f.byID[id]
	if !ok {
		return nil, errors.New("no such task")
	}
	return child, nil
}

func (f *stubFactory) NewSubagent(kind string) (Subagent, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return nil, "", err
	}
	f.issued++
	id := "task-" + string(rune('a'+f.issued-1))
	child := f.next
	if child == nil {
		child = &stubSubagent{final: "report from " + id}
	}
	f.byID[id] = child
	return child, id, nil
}

func taskTool(factory SubagentFactory) *TaskTool {
	// Background is the only mode, so every test tool carries a delivery
	// hook; tests that assert on reports replace it with their own channel.
	return &TaskTool{Factory: factory, MaxConcurrent: 5, MaxDepth: 1, WallClock: 30 * time.Second,
		Deliver: func(TaskCompletion) {}}
}

// deliveries swaps in a capturing delivery hook and returns its channel.
func deliveries(tt *TaskTool) chan TaskCompletion {
	ch := make(chan TaskCompletion, 16)
	tt.Deliver = func(c TaskCompletion) { ch <- c }
	return ch
}

func nextDelivery(t *testing.T, ch chan TaskCompletion) TaskCompletion {
	t.Helper()
	select {
	case done := <-ch:
		return done
	case <-time.After(5 * time.Second):
		t.Fatal("the background child never delivered its report")
		return TaskCompletion{}
	}
}

func spec(t *testing.T, tool *TaskTool, args map[string]any) map[string]any {
	t.Helper()
	s, err := tool.Translate(args)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	return s.Args
}

// A hard stop cancels BaseContext, and the child reports as failed rather
// than vanishing. The tool call context cannot do this job: the call
// returns at once, so its context is gone before the child finishes.
func TestTaskBaseContextCancelsChild(t *testing.T) {
	factory := newStubFactory()
	release := make(chan struct{})
	factory.next = &stubSubagent{block: release}
	tool := taskTool(factory)
	delivered := deliveries(tool)
	ctx, cancel := context.WithCancel(context.Background())
	tool.BaseContext = ctx
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "cancel child", "prompt": "wait"})
	out, err := tool.RunContext(context.Background(), operationSpec(sp))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "Background task started.") {
		t.Fatalf("the ack does not say the child is running:\n%s", out)
	}
	cancel()
	done := nextDelivery(t, delivered)
	if done.State != "failed" {
		t.Errorf("cancelled child delivered state %q, want failed", done.State)
	}
}

func TestTaskDelegatesInBackgroundAndDeliversTheReport(t *testing.T) {
	factory := newStubFactory()
	factory.next = &stubSubagent{final: "the provider exposes xai under provider:xai", requests: 3}
	tool := taskTool(factory)
	delivered := deliveries(tool)

	sp := spec(t, tool, map[string]any{
		"subagent_type": "explore", "description": "find the xai routes", "prompt": "look in callback.go",
	})
	out, err := tool.run(context.Background(), operationSpec(sp))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// The ack carries the id, the only way to resume, and says the child is
	// still running: the report itself has not arrived yet.
	if !strings.Contains(out, "Task id: task-a") || !strings.Contains(out, "Background task started.") {
		t.Errorf("the ack does not identify the running task:\n%s", out)
	}
	if strings.Contains(out, "the provider exposes xai") {
		t.Errorf("the report leaked into the ack instead of arriving as a message:\n%s", out)
	}
	done := nextDelivery(t, delivered)
	if done.ID != "task-a" || done.State != "completed" || !strings.Contains(done.Final, "the provider exposes xai") {
		t.Errorf("delivery = %+v, want the completed report for task-a", done)
	}
}

// A child stopped at its budget must not read as a finished one. Presenting a
// partial report as complete is how a model proceeds on a wrong belief.
func TestTaskDeliveryMarksAStoppedChild(t *testing.T) {
	factory := newStubFactory()
	factory.next = &stubSubagent{final: "partial findings", requests: 30}
	tool := taskTool(factory)
	delivered := deliveries(tool)
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "long job", "prompt": "go"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err != nil {
		t.Fatal(err)
	}
	done := nextDelivery(t, delivered)
	if done.State != "stopped" {
		t.Errorf("a budget-stopped child delivered as %q, want stopped", done.State)
	}
	if !strings.Contains(done.Final, "partial") {
		t.Errorf("the partial report should still be delivered:\n%s", done.Final)
	}
}

func TestTaskRefusesToExceedFiveConcurrentChildren(t *testing.T) {
	factory := newStubFactory()
	tool := taskTool(factory)
	if got := tool.MaxConcurrent; got != 5 {
		t.Fatalf("ceiling is %d, want 5", got)
	}
	release := make(chan struct{})
	factory.next = &stubSubagent{block: release}
	for i := 0; i < 5; i++ {
		sp, err := tool.Translate(map[string]any{"subagent_type": "general", "description": "d", "prompt": "p"})
		if err != nil {
			t.Fatal(err)
		}
		out, err := tool.run(context.Background(), sp)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		if !strings.Contains(out, "Background task started.") {
			t.Fatalf("start %d did not ack as running:\n%s", i, out)
		}
	}
	if live := tool.LiveCount(); live != 5 {
		t.Fatalf("%d slots held, want 5", live)
	}
	// The sixth is refused, not queued. A queued child is invisible spend: it
	// keeps running after the parent has been told something else.
	sp, err := tool.Translate(map[string]any{"subagent_type": "general", "description": "d", "prompt": "p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.run(context.Background(), sp); err == nil {
		t.Error("the sixth child was accepted")
	} else if !strings.Contains(err.Error(), "limit") {
		t.Errorf("the refusal does not mention the limit: %v", err)
	}
	close(release)
	waitFor(t, "the slots to free", func() bool { return tool.LiveCount() == 0 && tool.InflightCount() == 0 })
}

// The slot must be released when the factory fails, or one bad call leaks a slot
// and the ceiling ratchets down for the rest of the session.
func TestTaskReleasesItsSlotWhenTheChildCannotStart(t *testing.T) {
	factory := newStubFactory()
	factory.failNext = errors.New("no model available")
	tool := taskTool(factory)
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "d", "prompt": "p"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err == nil {
		t.Fatal("expected the failed start to be reported")
	}
	if tool.LiveCount() != 0 {
		t.Errorf("%d slots leaked after a failed start", tool.LiveCount())
	}
}

func TestTaskResumeReusesTheSameChildInBackground(t *testing.T) {
	factory := newStubFactory()
	original := &stubSubagent{final: "first pass", requests: 2}
	factory.next = original
	tool := taskTool(factory)
	delivered := deliveries(tool)

	sp, err := tool.Translate(map[string]any{"subagent_type": "general", "description": "d", "prompt": "start"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.run(context.Background(), sp); err != nil {
		t.Fatal(err)
	}
	if done := nextDelivery(t, delivered); !strings.Contains(done.Final, "first pass") {
		t.Fatalf("the first run did not deliver the child's answer: %+v", done)
	}

	// The child keeps its own state, so a resumed call comes back from the same
	// object. Replacing the factory's template must not change that: the template
	// is only consulted when a child is created.
	factory.next = &stubSubagent{final: "a different child entirely", requests: 2}
	original.final = "second pass, with what the first pass learned"

	sp, err = tool.Translate(map[string]any{"prompt": "more", "task_id": "task-a"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.run(context.Background(), sp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Background task started.") {
		t.Fatalf("resume did not ack as running:\n%s", out)
	}
	done := nextDelivery(t, delivered)
	if factory.issued != 1 {
		t.Errorf("%d children were created, want 1; a resume must reuse the child", factory.issued)
	}
	if !strings.Contains(done.Final, "second pass") {
		t.Errorf("the resumed child did not answer: %+v", done)
	}
	if strings.Contains(done.Final, "a different child entirely") {
		t.Errorf("a second child answered the resume: %+v", done)
	}
}

// Resuming a child that is still running would drive one session from two
// goroutines. Background makes that reachable, so it is refused by name.
func TestTaskRefusesToResumeARunningChild(t *testing.T) {
	factory := newStubFactory()
	release := make(chan struct{})
	factory.next = &stubSubagent{block: release}
	tool := taskTool(factory)
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "d", "prompt": "start"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err != nil {
		t.Fatal(err)
	}
	sp = spec(t, tool, map[string]any{"prompt": "more", "task_id": "task-a"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err == nil ||
		!strings.Contains(err.Error(), "still running") {
		t.Errorf("resuming a running child produced %v, want a still-running refusal", err)
	}
	close(release)
	waitFor(t, "the child to finish", func() bool { return tool.InflightCount() == 0 })
}

func TestTaskRefusesAnUnknownResumeID(t *testing.T) {
	tool := taskTool(newStubFactory())
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "d", "prompt": "p", "task_id": "nope"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err == nil {
		t.Error("an unknown task_id was accepted; the parent would think it resumed something")
	}
}

// A child must not be able to spawn a grandchild. This is the guard against
// exponential fan-out, and it belongs in Translate so a crafted call cannot skip it.
func TestTaskRefusesToNest(t *testing.T) {
	tool := taskTool(newStubFactory())
	_, err := tool.Translate(map[string]any{
		"subagent_type": "general", "description": "d", "prompt": "p", "_depth": 1,
	})
	if err == nil {
		t.Fatal("a nested delegation was accepted")
	}
	if !strings.Contains(err.Error(), "cannot hand work off again") {
		t.Errorf("the refusal does not explain the rule: %v", err)
	}
}

func TestTaskRejectsUnknownSubagentType(t *testing.T) {
	tool := taskTool(newStubFactory())
	_, err := tool.Translate(map[string]any{"subagent_type": "root", "description": "d", "prompt": "p"})
	if err == nil {
		t.Fatal("an unknown subagent_type was accepted")
	}
	if !strings.Contains(err.Error(), "explore") {
		t.Errorf("the refusal should name the valid types: %v", err)
	}
}

// A child starts blind. An empty brief is a guaranteed wasted run, so it is
// refused at translation rather than after a model request has been paid for.
func TestTaskRequiresABrief(t *testing.T) {
	tool := taskTool(newStubFactory())
	_, err := tool.Translate(map[string]any{"subagent_type": "explore", "description": "d", "prompt": "  "})
	if err == nil {
		t.Fatal("an empty brief was accepted")
	}
	if !strings.Contains(err.Error(), "cannot see this conversation") {
		t.Errorf("the refusal should say why: %v", err)
	}
}

func TestTaskWithoutAFactoryFailsClearly(t *testing.T) {
	tool := &TaskTool{}
	sp, err := tool.Translate(map[string]any{"subagent_type": "explore", "description": "d", "prompt": "p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(sp); err == nil || !strings.Contains(err.Error(), "background agents are not available here") {
		t.Errorf("a missing factory produced %v, want a clear refusal", err)
	}
}

// The budget is graduated, and the graduation has to be an ordering: warn, then
// force a yield, then give up. If the yield point were below the warning the
// child would be stopped before it was ever told to wrap up.
func TestRequestBudgetIsGraduated(t *testing.T) {
	b := DefaultRequestBudget()
	if b.Soft <= 0 {
		t.Fatalf("soft budget is %d", b.Soft)
	}
	if b.YieldAt <= b.Soft {
		t.Errorf("yield at %d is not after the soft budget %d", b.YieldAt, b.Soft)
	}
	if b.HardAfter <= 0 {
		t.Errorf("no grace after the yield, so a child told to wrap up is cut off mid-report: %d", b.HardAfter)
	}
}

// A child spawned alongside others is told which other tasks are running, by id,
// kind and description. A child never sees the parent's conversation, so without
// this list it cannot tell a file conflict from a coincidence: its siblings do
// not exist anywhere in its input.
func TestTaskBriefListsConcurrentSiblingsByDescription(t *testing.T) {
	factory := newStubFactory()
	release := make(chan struct{})
	shared := &stubSubagent{block: release}
	factory.next = shared
	tool := taskTool(factory)

	start := func(description string) {
		t.Helper()
		sp, err := tool.Translate(map[string]any{"subagent_type": "general", "description": description, "prompt": "do the work"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tool.run(context.Background(), sp); err != nil {
			t.Fatal(err)
		}
	}
	start("find the routes")
	waitFor(t, "the first child's brief", func() bool { return len(shared.seenBriefs()) == 1 })

	// The description is stored on the record while the child runs, because the
	// record is what the sibling list of a later child is built from.
	tool.mu.Lock()
	rec, ok := tool.records["task-a"]
	tool.mu.Unlock()
	if !ok {
		t.Fatal("no record for the running child")
	}
	if rec.description != "find the routes" {
		t.Errorf("stored description is %q, want %q", rec.description, "find the routes")
	}

	start("summarise the config")
	waitFor(t, "the second child's brief", func() bool { return len(shared.seenBriefs()) == 2 })

	briefs := shared.seenBriefs()
	// The first child started alone and must not be told about itself.
	if strings.Contains(briefs[0], "task-a") {
		t.Errorf("a child was listed in its own brief:\n%s", briefs[0])
	}
	for _, want := range []string{"task-a", "type: general", "find the routes"} {
		if !strings.Contains(briefs[1], want) {
			t.Errorf("the second child's brief does not carry %q, so it cannot tell who else is running:\n%s", want, briefs[1])
		}
	}

	close(release)
	// A record outliving its child describes a run nobody can see, and the map
	// would grow for the life of the process.
	waitFor(t, "the records to clear", func() bool {
		tool.mu.Lock()
		defer tool.mu.Unlock()
		return len(tool.records) == 0 && tool.inflight == 0
	})
}

func TestTaskRecordIsRemovedAfterCompletion(t *testing.T) {
	tool := taskTool(newStubFactory())
	delivered := deliveries(tool)
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "quick job", "prompt": "p"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err != nil {
		t.Fatal(err)
	}
	nextDelivery(t, delivered)
	tool.mu.Lock()
	defer tool.mu.Unlock()
	if n := len(tool.records); n != 0 {
		t.Errorf("%d records left after a completed child", n)
	}
}

// The failure path takes a different route out of runBackground, so it needs
// its own assertion: a failed child is the one most likely to be retried, and
// a stale record would then be listed as a live sibling.
func TestTaskRecordIsRemovedWhenTheChildFails(t *testing.T) {
	factory := newStubFactory()
	factory.next = &stubSubagent{err: errors.New("provider exploded")}
	tool := taskTool(factory)
	delivered := deliveries(tool)
	sp := spec(t, tool, map[string]any{"subagent_type": "general", "description": "doomed", "prompt": "p"})
	if _, err := tool.run(context.Background(), operationSpec(sp)); err != nil {
		t.Fatal(err)
	}
	if done := nextDelivery(t, delivered); done.State != "failed" {
		t.Errorf("failing child delivered as %q, want failed", done.State)
	}
	tool.mu.Lock()
	defer tool.mu.Unlock()
	if _, ok := tool.records["task-a"]; ok {
		t.Error("the failed child's record was never removed, so it would be listed as a live sibling")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// operationSpec is a small helper so the tests read as calls rather than as
// struct literals at every site.
func operationSpec(args map[string]any) operation.Spec {
	return operation.Spec{Type: "task", Args: args}
}

func TestBudgetForScalesByUrgency(t *testing.T) {
	low := BudgetFor("low")
	normal := BudgetFor("")
	high := BudgetFor("high")
	if !(low.Soft < normal.Soft && normal.Soft < high.Soft) {
		t.Fatalf("soft ladder broken: low=%d normal=%d high=%d", low.Soft, normal.Soft, high.Soft)
	}
	if normal != DefaultRequestBudget() {
		t.Fatalf("empty urgency must be the default: %+v", normal)
	}
	if high.YieldAt != 60 || high.HardAfter != 5 {
		t.Fatalf("high ladder shape changed: %+v", high)
	}
}

func TestTaskTranslateCarriesUrgency(t *testing.T) {
	spec, err := (&TaskTool{}).Translate(map[string]any{
		"subagent_type": "explore", "description": "look", "prompt": "find it", "urgency": "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Args["urgency"] != "high" {
		t.Fatalf("urgency lost: %+v", spec.Args)
	}
	if _, err := (&TaskTool{}).Translate(map[string]any{"subagent_type": "explore", "description": "l", "prompt": "p", "urgency": "urgent"}); err == nil {
		t.Fatal("unknown urgency must be refused")
	}
}
