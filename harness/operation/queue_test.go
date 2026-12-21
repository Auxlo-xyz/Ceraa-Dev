package operation

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Lane behaviour is the whole point of the change: two lanes run at once, one
// lane runs in arrival order.
type laneRunner struct {
	mu       sync.Mutex
	order    []string
	running  int
	peak     int
	held     chan struct{}
	seen     chan string
	release  chan struct{}
	inFlight int
}

func (r *laneRunner) RunTool(ctx context.Context, spec Spec) (string, time.Duration, error) {
	r.mu.Lock()
	r.order = append(r.order, spec.Args["name"].(string))
	r.inFlight++
	if r.inFlight > r.peak {
		r.peak = r.inFlight
	}
	r.mu.Unlock()
	select {
	case r.seen <- spec.Args["name"].(string):
	case <-ctx.Done():
	}
	select {
	case <-r.release:
	case <-time.After(5 * time.Second):
	}
	r.mu.Lock()
	r.inFlight--
	r.mu.Unlock()
	return "ok", 0, nil
}

func newLaneRunner() *laneRunner {
	return &laneRunner{seen: make(chan string, 16), release: make(chan struct{})}
}

func (r *laneRunner) drain(n int, timeout time.Duration) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		select {
		case name := <-r.seen:
			out = append(out, name)
		case <-time.After(timeout):
			return out
		}
	}
	return out
}

func (r *laneRunner) peakInFlight() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peak
}

func (r *laneRunner) started() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.order)
}

// waitForState polls a positive state condition until it holds or the
// deadline passes. It replaces sleep-based negative assertions: instead of
// waiting a fixed interval and hoping a forbidden start would have happened
// by then, the test waits until the queue state proves where every
// operation is (started, queued, or blocked on a full slot channel), and
// only then asserts the negative.
func waitForState(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("state never reached: %s", what)
}

// queuedTotal counts operations still sitting in lane queues. An operation
// that left its queue but has not started is blocked acquiring a slot or
// the lane, which is exactly the state the negative assertions need.
func queuedTotal(mgr *LocalManager) int {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	total := 0
	for _, pending := range mgr.queues {
		total += len(pending)
	}
	return total
}

// Two lanes are independent: an operation in one does not wait for the other.
func TestDistinctLanesRunConcurrently(t *testing.T) {
	runner := newLaneRunner()
	mgr := NewWithBuffer(runner, 16)
	mgr.SetConcurrencyLimit(8)
	mgr.AddSequential(Operation{ID: "file-1", Spec: Spec{Type: "browser_click", Args: map[string]any{"name": "file-1"}}}, "file")
	mgr.AddSequential(Operation{ID: "browser-1", Spec: Spec{Type: "browser_click", Args: map[string]any{"name": "browser-1"}}}, "browser")
	// Both must announce themselves while neither is allowed to finish, which is
	// only possible if they are running at the same time.
	got := runner.drain(2, 2*time.Second)
	if len(got) != 2 {
		t.Fatalf("only %v started within the window", got)
	}
	close(runner.release)
	for i := 0; i < 2; i++ {
		select {
		case <-mgr.Results():
		case <-time.After(5 * time.Second):
			t.Fatal("result timeout")
		}
	}
}

// One lane is exclusion with order: the second operation must not start until
// the first has finished, and it must be the second that arrives.
func TestOneLaneIsExclusiveAndOrdered(t *testing.T) {
	runner := newLaneRunner()
	mgr := NewWithBuffer(runner, 16)
	mgr.SetConcurrencyLimit(8)
	for _, name := range []string{"a", "b", "c"} {
		mgr.AddSequential(Operation{ID: name, Spec: Spec{Type: "browser_click", Args: map[string]any{"name": name}}}, "file")
	}
	// Only the first may start while nothing is released. Wait until the
	// other two are provably still queued behind it, then assert.
	waitForState(t, "a started with b and c queued", func() bool {
		return runner.started() == 1 && queuedTotal(mgr) == 2
	})
	if got := runner.drain(1, time.Second); len(got) != 1 || got[0] != "a" {
		t.Fatalf("first to start = %v, want [a]", got)
	}
	if peak := runner.peakInFlight(); peak != 1 {
		t.Fatalf("%d ran at once inside one lane, want 1", peak)
	}
	close(runner.release)
	rest := runner.drain(2, 3*time.Second)
	if len(rest) != 2 || rest[0] != "b" || rest[1] != "c" {
		t.Fatalf("order after a = %v, want [b c]", rest)
	}
	for i := 0; i < 3; i++ {
		select {
		case <-mgr.Results():
		case <-time.After(5 * time.Second):
			t.Fatal("result timeout")
		}
	}
}

// An unnamed queue is the default lane, so a tool that names nothing still
// serialises against everything else on it.
func TestUnnamedQueueFallsBackToTheDefaultLane(t *testing.T) {
	runner := newLaneRunner()
	mgr := NewWithBuffer(runner, 16)
	mgr.SetConcurrencyLimit(8)
	mgr.AddSequential(Operation{ID: "a", Spec: Spec{Type: "browser_click", Args: map[string]any{"name": "a"}}}, "")
	mgr.AddSequential(Operation{ID: "b", Spec: Spec{Type: "browser_click", Args: map[string]any{"name": "b"}}}, "")
	waitForState(t, "a started with b queued on the default lane", func() bool {
		return runner.started() == 1 && queuedTotal(mgr) == 1
	})
	if got := runner.drain(1, time.Second); len(got) != 1 || got[0] != "a" {
		t.Fatalf("first to start = %v, want [a]", got)
	}
	if peak := runner.peakInFlight(); peak != 1 {
		t.Fatalf("%d ran at once on the default lane, want 1", peak)
	}
	close(runner.release)
	runner.drain(1, 3*time.Second)
	for i := 0; i < 2; i++ {
		select {
		case <-mgr.Results():
		case <-time.After(5 * time.Second):
			t.Fatal("result timeout")
		}
	}
}

// A lane takes a slot of the shared budget while it runs, so lanes cannot
// multiply the concurrency limit.
func TestLanesRespectTheSharedConcurrencyLimit(t *testing.T) {
	runner := newLaneRunner()
	mgr := NewWithBuffer(runner, 32)
	mgr.SetConcurrencyLimit(2)
	for _, lane := range []string{"a", "b", "c"} {
		for i := 0; i < 4; i++ {
			name := lane + string(rune('0'+i))
			mgr.AddSequential(Operation{ID: name, Spec: Spec{Type: "browser_click", Args: map[string]any{"name": name}}}, lane)
		}
	}
	// Synchronise on the state that proves the limit binds: two started,
	// the shared slot channel full, and the remaining nine still queued
	// (the third lane head has left its queue and is blocked on a slot).
	// At that point a third start is impossible without breaking the
	// limit, so the peak assertion needs no sleep.
	waitForState(t, "two running, slots full, nine queued", func() bool {
		return runner.started() == 2 && len(mgr.slots) == 2 && queuedTotal(mgr) == 9
	})
	if peak := runner.peakInFlight(); peak != 2 {
		t.Fatalf("peak concurrency %d, want exactly the limit of 2", peak)
	}
	close(runner.release)
	for i := 0; i < 12; i++ {
		select {
		case <-mgr.Results():
		case <-time.After(5 * time.Second):
			t.Fatal("result timeout")
		}
	}
}
