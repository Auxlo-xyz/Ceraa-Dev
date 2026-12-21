package waiter

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// FuzzWaiterAnswerCancel drives waiters through start, answer, and cancel
// against a model with at most one live waiter per key. Invariants: an
// answer is accepted exactly when a waiter is parked under that key, the
// parked waiter receives that answer and no other, a cancelled waiter
// returns the context error, and no registration survives resolution.
//
// Duplicate live waiters on one key are deliberately not modelled: the
// second registration overwrites the first today, which is P1 item 11
// (waiter duplicate-key rejection), not a contract to encode here.
func FuzzWaiterAnswerCancel(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{9, 18, 27, 36, 45, 54})
	f.Add([]byte{255, 254, 253, 252, 251})
	f.Fuzz(func(t *testing.T, ops []byte) {
		m := New()
		keys := []string{"r1", "r2", "r3"}
		type live struct {
			cancel context.CancelFunc
			result chan waitOutcome
		}
		parked := map[string]*live{}
		answers := 0

		resolve := func(key string) waitOutcome {
			t.Helper()
			waiter := parked[key]
			select {
			case outcome := <-waiter.result:
				delete(parked, key)
				if m.IsPending("s", key) {
					t.Fatalf("waiter %s still pending after resolving", key)
				}
				return outcome
			case <-time.After(5 * time.Second):
				t.Fatalf("waiter %s never resolved", key)
				return waitOutcome{}
			}
		}

		for step, b := range ops {
			key := keys[int(b>>3)%len(keys)]
			switch b % 3 {
			case 0: // start a waiter if the key is free
				if parked[key] != nil {
					break
				}
				ctx, cancel := context.WithCancel(context.Background())
				ready := make(chan struct{})
				result := make(chan waitOutcome, 1)
				go func() {
					answer, err := m.Wait(ctx, "s", key, time.Minute, time.Minute, "fuzz", func() { close(ready) })
					result <- waitOutcome{answer: answer, err: err}
				}()
				<-ready // registered before any answer can race it
				parked[key] = &live{cancel: cancel, result: result}
				if !m.IsPending("s", key) {
					t.Fatalf("step %d: waiter %s not pending after ready", step, key)
				}
			case 1: // answer: accepted exactly when parked
				answers++
				answer := fmt.Sprintf("answer-%d", answers)
				accepted := m.Answer("s", key, answer)
				if parked[key] == nil {
					if accepted {
						t.Fatalf("step %d: answer accepted with no waiter on %s", step, key)
					}
					break
				}
				if !accepted {
					t.Fatalf("step %d: answer refused with a waiter parked on %s", step, key)
				}
				outcome := resolve(key)
				if outcome.err != nil || outcome.answer != answer {
					t.Fatalf("step %d: waiter %s got %q/%v, want %q", step, key, outcome.answer, outcome.err, answer)
				}
				// A second answer finds nobody.
				if m.Answer("s", key, "again") {
					t.Fatalf("step %d: second answer accepted on %s", step, key)
				}
			case 2: // cancel: parked waiter returns the context error
				if parked[key] == nil {
					break
				}
				parked[key].cancel()
				outcome := resolve(key)
				if outcome.err != context.Canceled {
					t.Fatalf("step %d: cancelled waiter %s err = %v, want context.Canceled", step, key, outcome.err)
				}
			}
			if got, want := len(m.Pending("s")), len(parked); got != want {
				t.Fatalf("step %d: Pending = %d, model %d", step, got, want)
			}
		}
		for key, waiter := range parked {
			waiter.cancel()
			resolve(key)
		}
		if pending := m.Pending("s"); len(pending) != 0 {
			t.Fatalf("registrations survived: %v", pending)
		}
	})
}

type waitOutcome struct {
	answer string
	err    error
}
