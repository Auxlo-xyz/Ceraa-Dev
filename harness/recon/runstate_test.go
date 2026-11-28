package recon

import (
	"sync"
	"testing"
	"time"
)

func TestReserveRequestCeiling(t *testing.T) {
	s := NewBoundedState(10)
	if !s.ReserveRequest(2) || !s.ReserveRequest(2) {
		t.Fatal("first two reservations should pass")
	}
	if s.ReserveRequest(2) {
		t.Fatal("third reservation should hit the ceiling")
	}
	s.ReleaseRequest()
	if !s.ReserveRequest(2) {
		t.Fatal("released slot should be reusable")
	}
	if s.RequestCount() != 2 || s.RefusedCount() != 0 {
		t.Fatalf("requests=%d refused=%d", s.RequestCount(), s.RefusedCount())
	}
	s.RecordRefused()
	if s.RefusedCount() != 1 {
		t.Fatalf("refused=%d", s.RefusedCount())
	}
}

func TestAddErrorBounded(t *testing.T) {
	s := NewBoundedState(3)
	for i := 0; i < 5; i++ {
		s.AddError("boom")
	}
	got := s.ErrorSnapshot()
	if len(got) != 3 {
		t.Fatalf("errors=%d", len(got))
	}
}

func TestSetStoppedFirstReasonWinsAndCloses(t *testing.T) {
	s := NewBoundedState(10)
	s.SetStopped("first")
	s.SetStopped("second")
	if s.StoppedReason() != "first" {
		t.Fatalf("reason=%q", s.StoppedReason())
	}
	if !s.IsStopped() {
		t.Fatal("should be stopped")
	}
	select {
	case <-s.StopSignal():
	case <-time.After(time.Second):
		t.Fatal("stop signal never closed")
	}
}

func TestConcurrentReserve(t *testing.T) {
	s := NewBoundedState(10)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.ReserveRequest(10)
		}()
	}
	wg.Wait()
	if s.RequestCount() != 10 {
		t.Fatalf("requests=%d, want exactly the ceiling", s.RequestCount())
	}
}
