package waiter

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A second wait on the same key is rejected, and the first waiter still
// receives its answer: overwriting the registration delivered answers
// to the wrong waiter and deleted the survivor's registration.
func TestDuplicateWaiterRejected(t *testing.T) {
	m := New()
	result := make(chan string, 1)
	go func() {
		answer, err := m.Wait(context.Background(), "s", "r", time.Second, time.Minute, "test", nil)
		if err != nil {
			result <- "error: " + err.Error()
			return
		}
		result <- answer
	}()
	deadline := time.Now().Add(time.Second)
	for !m.IsPending("s", "r") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, err := m.Wait(context.Background(), "s", "r", time.Second, time.Minute, "test", nil); !errors.Is(err, ErrDuplicateWaiter) {
		t.Fatalf("second wait err = %v, want ErrDuplicateWaiter", err)
	}
	if !m.Answer("s", "r", "allowOnce") {
		t.Fatal("first waiter lost its registration")
	}
	if got := <-result; got != "allowOnce" {
		t.Fatalf("first waiter answer = %q", got)
	}
}
