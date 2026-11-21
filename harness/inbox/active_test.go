package inbox

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Steer delivers a prompt into the run whose inbox is registered for the
// session, and the runner-side drain sees it. That is the whole mid-run
// contract: the surface submits while the run is live and the run reads it at
// the next tool boundary.
func TestSteerDeliversToRegisteredInbox(t *testing.T) {
	in, err := New(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	RegisterActive("sess-1", in)
	defer ClearActive("sess-1")

	done := make(chan Submission, 1)
	go func() {
		for sub := range in.Output() {
			done <- sub
			return
		}
	}()
	if !Steer("sess-1", "check the failed test first") {
		t.Fatal("steer reported no delivery although the run is registered")
	}
	select {
	case sub := <-done:
		if sub.Kind != KindSteer {
			t.Fatalf("steer landed as kind %q", sub.Kind)
		}
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(sub.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Text != "check the failed test first" {
			t.Fatalf("steer text = %q", payload.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("steer never reached the inbox output")
	}
}

// A session with no live run rejects the steer: the surface keeps its own
// queueing path.
func TestSteerFailsWithoutActiveRun(t *testing.T) {
	if Steer("sess-nobody", "hello") {
		t.Fatal("steer succeeded with no run registered")
	}
}

// A prompt a finished run never read stays in the inbox for the owner to
// drain, and an empty whitespace steer is refused up front.
func TestDrainSteersReturnsLeftovers(t *testing.T) {
	in, err := New(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	RegisterActive("sess-2", in)
	defer ClearActive("sess-2")

	if Steer("sess-2", "   ") {
		t.Fatal("an empty steer was accepted")
	}
	if !Steer("sess-2", "and the second thing") {
		t.Fatal("the real steer was refused")
	}
	texts := DrainSteers(in)
	if len(texts) != 1 || texts[0] != "and the second thing" {
		t.Fatalf("DrainSteers = %v", texts)
	}
	if again := DrainSteers(in); len(again) != 0 {
		t.Fatalf("DrainSteers is not clearing: %v", again)
	}
}

// The registry maps sessions to inboxes without leaking across sessions or
// surviving the run.
func TestActiveRegistryScopesAndClears(t *testing.T) {
	a, _ := New(context.Background(), nil, 0)
	b, _ := New(context.Background(), nil, 0)
	RegisterActive("a", a)
	RegisterActive("b", b)
	if got, ok := ActiveInbox("a"); !ok || got != a {
		t.Fatal("session a did not resolve to its own inbox")
	}
	if got, ok := ActiveInbox("b"); !ok || got != b {
		t.Fatal("session b did not resolve to its own inbox")
	}
	ClearActive("a")
	if _, ok := ActiveInbox("a"); ok {
		t.Fatal("cleared session still resolves")
	}
	if _, ok := ActiveInbox("b"); !ok {
		t.Fatal("the clear took the wrong session out")
	}
}

// Concurrent steers from separate surface goroutines all land.
func TestSteerConcurrent(t *testing.T) {
	in, err := New(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	RegisterActive("sess-3", in)
	defer ClearActive("sess-3")
	seen := make(chan string, 8)
	go func() {
		for sub := range in.Output() {
			if sub.Kind == KindSteer {
				var payload struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(sub.Payload, &payload)
				seen <- payload.Text
			}
		}
	}()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			Steer("sess-3", fmt.Sprintf("steer %d", i))
		}(i)
	}
	wg.Wait()
	deadline := time.Now().Add(2 * time.Second)
	for len(seen) < 5 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(seen) != 5 {
		t.Fatalf("got %d of 5 steers", len(seen))
	}
}

// A run's context canceling at the exact moment the surface drains leftovers
// used to turn the drain into an endless zero-submission pump: run() closes
// out on exit, and a one-value receive on a closed channel is always ready,
// so the drain appended zero Submissions at CPU speed until the array ate
// the box (the 2026-11-21 06:04 balloon, ~500k zeros and a ~252 MB spike).
// The drain must stop on a closed channel instead.
func TestDrainStopsOnClosedOut(t *testing.T) {
	in, err := New(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{"text": "hi"})
	if err := in.Submit(context.Background(), Submission{ID: RequestID("t1"), Kind: KindSteer, Payload: payload, Received: time.Now()}); err != nil {
		t.Fatal(err)
	}
	in.Stop()
	done := make(chan []Submission, 1)
	go func() { done <- in.Drain() }()
	select {
	case got := <-done:
		if len(got) > 33 {
			t.Fatalf("drain returned %d submissions after close, want <= out buffer", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain spun on the closed out channel")
	}
}
