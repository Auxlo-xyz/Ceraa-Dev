package waiter

import (
	"context"
	"testing"
	"time"
)

func TestWaitResolvesOnAnswer(t *testing.T) {
	m := New()
	result := make(chan string, 1)
	go func() {
		answer, err := m.Wait(context.Background(), "s", "r", time.Second, time.Minute, "test", nil)
		if err != nil {
			result <- "error"
			return
		}
		result <- answer
	}()
	deadline := time.Now().Add(time.Second)
	for !m.IsPending("s", "r") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !m.Answer("s", "r", "allowOnce") {
		t.Fatal("expected pending waiter to resolve")
	}
	select {
	case answer := <-result:
		if answer != "allowOnce" {
			t.Fatalf("answer = %q", answer)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not resolve")
	}
	if m.IsPending("s", "r") {
		t.Fatal("waiter still pending after answer")
	}
}

func TestWaitTimesOut(t *testing.T) {
	m := New()
	_, err := m.Wait(context.Background(), "s", "r", 10*time.Millisecond, time.Minute, "question", nil)
	if err == nil || err.Error() != "no answer within a moment, so I am moving on without one" {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitHonorsContext(t *testing.T) {
	m := New()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.Wait(ctx, "s", "r", time.Minute, time.Minute, "test", nil)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for !m.IsPending("s", "r") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not return on cancel")
	}
}

func TestPendingListsSorted(t *testing.T) {
	m := New()
	m.mu.Lock()
	m.pending["s:b"] = make(chan string, 1)
	m.pending["s:a"] = make(chan string, 1)
	m.pending["other:x"] = make(chan string, 1)
	m.mu.Unlock()
	got := m.Pending("s")
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("pending = %v", got)
	}
	if !m.Answer("s", "a", "x") {
		t.Fatal("answer failed")
	}
	if m.Answer("s", "a", "y") {
		t.Fatal("second answer should not find the waiter")
	}
}
