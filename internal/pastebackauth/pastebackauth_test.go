package pastebackauth

import (
	"sync"
	"testing"
)

func TestCancelledOrFailedCannotExchange(t *testing.T) {
	cancelled := New("waiting-code")
	if !cancelled.Cancel() {
		t.Fatal("cancel from waiting refused")
	}
	if cancelled.BeginExchange() {
		t.Fatal("cancelled attempt began exchange")
	}
	failed := New("waiting-browser")
	if !failed.BeginExchange() || !failed.Fail() {
		t.Fatal("exchange then fail refused")
	}
	if failed.BeginExchange() {
		t.Fatal("failed attempt re-exchanged")
	}
	expired := New("waiting-code")
	expired.Expire()
	if expired.BeginExchange() {
		t.Fatal("expired attempt began exchange")
	}
}

func TestCancelExchangeRaceHasOneWinner(t *testing.T) {
	for i := 0; i < 200; i++ {
		m := New("waiting-code")
		var wg sync.WaitGroup
		results := make([]bool, 2)
		wg.Add(2)
		go func() { defer wg.Done(); results[0] = m.Cancel() }()
		go func() { defer wg.Done(); results[1] = m.BeginExchange() }()
		wg.Wait()
		if results[0] == results[1] {
			t.Fatalf("race outcome cancel=%v exchange=%v, want exactly one", results[0], results[1])
		}
	}
}

func TestHappyPathCommitsOnce(t *testing.T) {
	m := New("waiting-code")
	if !m.BeginExchange() || !m.BeginCommit() || !m.Succeed() {
		t.Fatal("happy path refused")
	}
	if !m.Committed() || m.Cancel() || m.BeginExchange() {
		t.Fatal("committed attempt moved again")
	}
}
