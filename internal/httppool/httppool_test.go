package httppool

import (
	"testing"
	"time"
)

func TestTransportIsShared(t *testing.T) {
	if Transport() != Transport() {
		t.Fatal("Transport handed out two different transports")
	}
	a, b := Default(), With(20*time.Second)
	if a == b {
		t.Fatal("With returned the shared default client instead of a fresh one")
	}
	if a.Transport != Transport() || b.Transport != Transport() {
		t.Fatal("clients are not on the shared transport")
	}
	if b.Timeout != 20*time.Second {
		t.Fatalf("With did not set the timeout: %v", b.Timeout)
	}
	if Default().Timeout != 0 {
		t.Fatal("Default carries a timeout")
	}
}
