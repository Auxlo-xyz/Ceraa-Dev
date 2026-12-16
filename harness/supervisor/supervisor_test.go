package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"ceraa/harness/inbox"
)

func TestPriorityOrder(t *testing.T) {
	s := New(Hooks{})
	s.mu.Lock()
	s.pending["k"] = []Event{
		{Class: Scheduled, Text: "job"},
		{Class: Prompt, Text: "first"},
		{Class: TaskResult, Text: "report"},
		{Class: Prompt, Text: "second"},
	}
	var order []string
	for {
		next, ok := s.popLocked("k")
		if !ok {
			break
		}
		order = append(order, next.Text)
	}
	s.mu.Unlock()
	want := []string{"first", "second", "report", "job"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

func TestWorkContextOutlivesRunsAndDiesOnStop(t *testing.T) {
	s := New(Hooks{})
	ctx := s.WorkContext("k")
	if again := s.WorkContext("k"); again != ctx {
		t.Fatal("the context was replaced between calls")
	}
	s.Finish("k")
	if err := ctx.Err(); err != nil {
		t.Fatalf("run end cancelled the session context: %v", err)
	}
	s.CancelWork("k")
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("explicit stop did not cancel: %v", err)
	}
	if fresh := s.WorkContext("k"); fresh.Err() != nil {
		t.Fatal("the context was not re-armed after a stop")
	}
}

// A scheduled job fired during a live run must wait for the slot, then run
// its own closure rather than the front-end's text path.
func TestScheduledWaitsBehindALiveRun(t *testing.T) {
	running := make(chan struct{})
	release := make(chan struct{})
	jobRan := make(chan struct{})
	var s *Supervisor
	s = New(Hooks{Start: func(key string, ev Event) {
		if ev.Run != nil {
			ev.Run()
			return
		}
		close(running)
		<-release
		s.Finish(key)
	}})
	s.Enqueue("42", "first", 0)
	<-running
	s.SubmitScheduled("42", func() { close(jobRan) })
	select {
	case <-jobRan:
		t.Fatal("the scheduled job ran while a run was live")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-jobRan:
	case <-time.After(2 * time.Second):
		t.Fatal("the scheduled job never ran after the slot freed")
	}
}

func TestKeysHaveIndependentSlots(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 4)
	s := New(Hooks{Start: func(key string, ev Event) {
		started <- key
		<-release
	}})
	s.Enqueue("a", "one", 0)
	s.Enqueue("b", "two", 0)
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("a busy key blocked another key")
		}
	}
	close(release)
}

func TestInboxIsReusedAndLeftoversDrain(t *testing.T) {
	s := New(Hooks{})
	in := s.Inbox("42")
	if in == nil {
		t.Fatal("no inbox")
	}
	if again := s.Inbox("42"); again != in {
		t.Fatal("the inbox was recreated instead of reused")
	}
	payload, _ := json.Marshal(inbox.TaskReport{TaskID: "task-a", Kind: "explore", State: "completed", Final: "found it"})
	if err := in.Submit(context.Background(), inbox.Submission{
		ID: "task:task-a", Kind: inbox.KindTaskResult, Payload: payload, Received: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		s.drainInboxLocked("42")
		got := append([]Event(nil), s.pending["42"]...)
		s.mu.Unlock()
		if len(got) == 1 {
			if got[0].Class != TaskResult || got[0].Text == "" {
				t.Fatalf("drained event = %+v", got[0])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the leftover report was never drained")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestClearDropsWaitingWork(t *testing.T) {
	release := make(chan struct{})
	var s *Supervisor
	s = New(Hooks{Start: func(key string, ev Event) {
		<-release
		s.Finish(key)
	}})
	defer close(release)
	s.Enqueue("42", "first", 0)
	s.Enqueue("42", "second", 0)
	if got := s.Queued(); got != 1 {
		t.Fatalf("queued = %d, want 1", got)
	}
	s.Clear("42")
	if got := s.Queued(); got != 0 {
		t.Fatalf("queued after clear = %d, want 0", got)
	}
}

// EnqueueRun carries the run closure through the queue, and its steer gate
// decides riding versus waiting: a prompt for another session must queue
// behind the live run, not steer into it.
func TestEnqueueRunQueuesWhenSteerRefuses(t *testing.T) {
	started := make(chan Event, 4)
	release := make(chan struct{})
	var s *Supervisor
	s = New(Hooks{Start: func(key string, ev Event) {
		started <- ev
		if ev.Text == "first" {
			<-release
		}
		s.Finish(key)
	}})
	ran := make(chan string, 2)
	s.EnqueueRun("g", "first", 1, func() { ran <- "first" }, nil)
	<-started
	s.EnqueueRun("g", "second", 2, func() { ran <- "second" }, func(string) bool { return false })
	if got := s.Queued(); got != 1 {
		t.Fatalf("queued = %d, want 1", got)
	}
	close(release)
	ev := <-started
	if ev.Text != "second" || ev.Run == nil {
		t.Fatalf("second event = %+v", ev)
	}
	ev.Run()
	if got := <-ran; got != "second" {
		t.Fatalf("ran = %q", got)
	}
	// A steer that accepts consumes the prompt without queueing.
	s.EnqueueRun("g", "third", 3, func() { ran <- "third" }, nil)
	<-started
	s.EnqueueRun("g", "ride", 4, func() { ran <- "ride" }, func(string) bool { return true })
	if got := s.Queued(); got != 0 {
		t.Fatalf("queued after accepted steer = %d", got)
	}
}
