package coordinator

import (
	"context"
	"strings"
	"testing"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

type stubChild struct {
	block chan struct{}
	final string
}

func (c *stubChild) Run(ctx context.Context, brief string, budget tool.RequestBudget) (tool.SubagentResult, error) {
	if c.block != nil {
		select {
		case <-c.block:
		case <-ctx.Done():
			return tool.SubagentResult{}, ctx.Err()
		}
	}
	return tool.SubagentResult{Final: c.final, Requests: 1}, nil
}

type stubFactory struct{ child *stubChild }

func (f *stubFactory) NewSubagent(kind string) (tool.Subagent, string, error) {
	return f.child, "task-a", nil
}

func (f *stubFactory) SubagentFor(id string) (tool.Subagent, error) { return f.child, nil }

func registryWithChild(child *stubChild) (*tool.Registry, *tool.TaskTool) {
	reg := tool.NewRegistry()
	tt := tool.NewTaskTool()
	tt.Factory = &stubFactory{child: child}
	reg.Register(tt)
	return reg, tt
}

// A surface that wires nothing still gets background delivery: the
// coordinator fills Deliver and creates the session inbox, so delegation
// works globally instead of refusing or running synchronously.
func TestCoordinatorWiresBackgroundDeliveryByDefault(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg, tt := registryWithChild(&stubChild{final: "found it"})
	r := New(RunnerConfig{SessionID: "parent", WaitForBackgroundTasks: true}, store, reg)
	if tt.Deliver == nil {
		t.Fatal("coordinator left Deliver unset; delegation would refuse on this surface")
	}
	if r.cfg.Inbox == nil {
		t.Fatal("coordinator created no session inbox for background reports")
	}
	spec, err := tt.Translate(map[string]any{
		"subagent_type": "explore", "description": "scan", "prompt": "look",
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tt.Run(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Background task started.") {
		t.Fatalf("delegation did not ack as running:\n%s", out)
	}
	sess := &sessionstore.Session{ID: "parent", Version: 2}
	if err := r.waitForTaskReports(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if len(sess.Messages) != 1 || !strings.Contains(sess.Messages[0].Content, "found it") {
		t.Fatalf("report not appended to the session: %+v", sess.Messages)
	}
	if tt.InflightCount() != 0 {
		t.Errorf("inflight = %d after delivery, want 0", tt.InflightCount())
	}
}

// A surface with its own wake path keeps its Deliver: the shared wiring
// fills gaps, it does not override Telegram's supervisor delivery.
func TestCoordinatorKeepsSurfaceDelivery(t *testing.T) {
	reg, tt := registryWithChild(&stubChild{final: "x"})
	delivered := make(chan tool.TaskCompletion, 1)
	tt.Deliver = func(c tool.TaskCompletion) { delivered <- c }
	New(RunnerConfig{SessionID: "parent"}, nil, reg)
	spec, err := tt.Translate(map[string]any{
		"subagent_type": "explore", "description": "scan", "prompt": "look",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tt.Run(spec); err != nil {
		t.Fatal(err)
	}
	select {
	case done := <-delivered:
		if done.Final != "x" {
			t.Errorf("surface delivery got %+v", done)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("surface Deliver was replaced or never called")
	}
}

// The wait holds until the child actually finishes, then appends: a
// one-shot surface must not end its turn under a running child.
func TestWaitForTaskReportsBlocksUntilDelivery(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	reg, tt := registryWithChild(&stubChild{block: release, final: "late report"})
	r := New(RunnerConfig{SessionID: "parent", WaitForBackgroundTasks: true}, store, reg)
	spec, err := tt.Translate(map[string]any{
		"subagent_type": "general", "description": "job", "prompt": "go",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tt.Run(spec); err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "parent", Version: 2}
	done := make(chan error, 1)
	go func() { done <- r.waitForTaskReports(context.Background(), sess) }()
	select {
	case err := <-done:
		t.Fatalf("wait returned before the child finished: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait never returned after delivery")
	}
	if len(sess.Messages) != 1 || !strings.Contains(sess.Messages[0].Content, "late report") {
		t.Fatalf("report not appended: %+v", sess.Messages)
	}
}
