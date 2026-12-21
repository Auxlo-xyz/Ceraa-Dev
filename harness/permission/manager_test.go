package permission

import (
	"context"
	"testing"
	"time"
)

func TestManagerWaitsForDecision(t *testing.T) {
	manager := NewManager()
	result := make(chan string, 1)
	go func() {
		decision, err := manager.Create(context.Background(), "session", "request", "write", time.Second, nil)
		if err != nil {
			result <- "error"
			return
		}
		result <- string(decision)
	}()
	deadline := time.Now().Add(time.Second)
	for !manager.IsPending("session", "request") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !manager.Answer("session", "request", DecisionAllowOnce) {
		t.Fatal("expected pending permission to resolve")
	}
	select {
	case decision := <-result:
		if decision != "allowOnce" {
			t.Fatalf("decision = %q", decision)
		}
	case <-time.After(time.Second):
		t.Fatal("permission did not resolve")
	}
}

func TestManagerAlwaysAllow(t *testing.T) {
	manager := NewManager()
	manager.AllowAlways("read")
	decision, err := manager.Create(context.Background(), "session", "request", "read", time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if decision != "allowAlways" {
		t.Fatalf("decision = %q", decision)
	}
}

func TestManagerAlwaysAllowIsScoped(t *testing.T) {
	manager := NewManager()
	manager.AllowAlwaysScoped("u1:c1", "bash")
	if !manager.IsAlwaysAllowed("u1:c1", "bash") {
		t.Fatal("grant missing in its own scope")
	}
	for _, scope := range []string{"", "u1:c-9", "u2:c-9", "u2:c2"} {
		if manager.IsAlwaysAllowed(scope, "bash") {
			t.Fatalf("grant leaked into scope %q", scope)
		}
	}
	decision, err := manager.CreateScoped(context.Background(), "s", "r", "bash", "u1:c1", time.Second, nil)
	if err != nil || decision != "allowAlways" {
		t.Fatalf("scoped create = %q, %v", decision, err)
	}
	manager.ClearAlwaysScoped("u1:c1", "bash")
	if manager.IsAlwaysAllowed("u1:c1", "bash") {
		t.Fatal("grant survived clear")
	}
}

func TestManagerForcedIgnoresGrant(t *testing.T) {
	manager := NewManager()
	manager.AllowAlwaysScoped("u2:c-9", "bash")
	result := make(chan string, 1)
	go func() {
		decision, err := manager.CreateForced(context.Background(), "s", "r", time.Second, nil)
		if err != nil {
			result <- "error"
			return
		}
		result <- string(decision)
	}()
	deadline := time.Now().Add(time.Second)
	for !manager.IsPending("s", "r") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !manager.Answer("s", "r", DecisionAllowOnce) {
		t.Fatal("forced request did not park despite grant")
	}
	if decision := <-result; decision != "allowOnce" {
		t.Fatalf("decision = %q", decision)
	}
}
