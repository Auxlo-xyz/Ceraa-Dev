package hermesauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// pendingPortal mints a code and keeps answering "not approved yet", so a
// started flow stays live until something (cancel, expiry) ends it.
func pendingPortal(t *testing.T) *Store {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/oauth/device/code") {
			_, _ = w.Write([]byte(`{"device_code":"dev-p","user_code":"USER-P","verification_uri":"https://portal.example/verify","expires_in":600,"interval":1}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
	}))
	t.Cleanup(srv.Close)
	store := NewStore()
	store.Home = t.TempDir()
	store.PortalURL = srv.URL
	store.HTTPClient = srv.Client()
	return store
}

// failingPortal mints a code, then refuses the poll with a terminal OAuth
// error, so a started flow ends as "failed" without a user ever approving.
func failingPortal(t *testing.T) *Store {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/oauth/device/code") {
			_, _ = w.Write([]byte(`{"device_code":"dev-x","user_code":"USER-X","verification_uri":"https://portal.example/verify","expires_in":600,"interval":1}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"access_denied","error_description":"user refused"}`))
	}))
	t.Cleanup(srv.Close)
	store := NewStore()
	store.Home = t.TempDir()
	store.PortalURL = srv.URL
	store.HTTPClient = srv.Client()
	return store
}

func deadlinePassed(d <-chan time.Time) bool {
	select {
	case <-d:
		return true
	default:
		return false
	}
}

// A device login has to finish on its own. The user approves the code in a
// browser and never touches the bot again, so without a completion callback the
// credential lands silently and the provider never activates. Both terminal
// branches here are driven by real flows: the poll loop's failure path and the
// cancel button.
func TestTerminalStatesReachTheCompletionSubscriber(t *testing.T) {
	manager := NewLoginManager(failingPortal(t))
	var mu sync.Mutex
	var got []TerminalState
	manager.SetOnComplete(func(state TerminalState) {
		mu.Lock()
		got = append(got, state)
		mu.Unlock()
	})

	flow, err := manager.Start(context.Background(), "nous")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(20 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 || deadlinePassed(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	if len(got) != 1 {
		mu.Unlock()
		t.Fatalf("got %d terminal states, want 1", len(got))
	}
	if got[0].Status != StatusFailed {
		mu.Unlock()
		t.Errorf("status = %q, want %q", got[0].Status, StatusFailed)
	}
	if got[0].FlowID != flow.ID || got[0].Provider != "nous" {
		mu.Unlock()
		t.Errorf("state lost its identity: %+v", got[0])
	}
	mu.Unlock()

	// The cancel path reports too, and it is the one terminal state the user
	// triggers themselves. The portal here never approves, so the flow is
	// still live when the cancel lands; failingPortal's refusal would end it
	// as failed before Cancel could run.
	canceled := NewLoginManager(pendingPortal(t))
	var mu2 sync.Mutex
	var got2 []TerminalState
	canceled.SetOnComplete(func(state TerminalState) {
		mu2.Lock()
		got2 = append(got2, state)
		mu2.Unlock()
	})
	cflow, err := canceled.Start(context.Background(), "nous")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := canceled.Cancel(cflow.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	deadline2 := time.After(20 * time.Second)
	for {
		mu2.Lock()
		n := len(got2)
		mu2.Unlock()
		if n > 0 || deadlinePassed(deadline2) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu2.Lock()
	defer mu2.Unlock()
	if len(got2) != 1 || got2[0].Status != StatusCanceled {
		t.Fatalf("cancel reported %+v, want one %q", got2, StatusCanceled)
	}
}

// The callback runs outside the manager lock, so a subscriber that calls back
// into the manager must not deadlock. Codex needed the same guarantee and it is
// the reason the shared manager calls its subscriber outside every lock.
func TestCompletionSubscriberCanUseTheManager(t *testing.T) {
	m := NewLoginManager(failingPortal(t))
	done := make(chan struct{})
	m.SetOnComplete(func(state TerminalState) {
		// Touching the manager from inside the callback is the deadlock case.
		m.ListFlows()
		close(done)
	})
	if _, err := m.Start(context.Background(), "nous"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the subscriber deadlocked against the manager lock")
	}
}

// No subscriber must not panic, and a second cancel on a finished flow must be
// safe: the cancel button stays on screen after a flow ends.
func TestFinishWithoutSubscriberIsSafe(t *testing.T) {
	m := NewLoginManager(failingPortal(t))
	flow, err := m.Start(context.Background(), "nous")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(flow.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := m.Cancel(flow.ID); err != nil {
		t.Fatalf("second cancel: %v", err)
	}
}

// Start still refuses non-Nous providers. A subscriber must not change which
// providers can start a native login.
func TestStartRefusesUnsupportedProvider(t *testing.T) {
	m := NewLoginManager(&Store{Home: t.TempDir()})
	if _, err := m.Start(context.Background(), "xai-oauth"); err == nil {
		t.Fatal("expected an error for a provider without a native login")
	}
}
