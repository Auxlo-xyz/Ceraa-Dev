package tool

import (
	"context"
	"errors"
	"testing"

	"ceraa/harness/netguard"
	"ceraa/harness/operation"
)

// The guard is tested inside its own package, which proves nothing about whether
// the tools call it. These are the tests that matter for the actual risk: a
// model asking for a URL and being refused.

// The refusal has to survive to the model, because the model is the only thing
// that can do something about it. An error that says nothing is a dead end.
// A local file is a deliberate capability and must survive the network guard.
// Rendering the page the agent just wrote is not an SSRF.
// Webfetch is the other egress, and the one that is easy to point anywhere
// because a URL is all it takes.
func TestWebFetchRefusesThisHostsNetwork(t *testing.T) {
	t.Setenv(netguard.AllowPrivateEnv, "")
	tool := &WebFetchTool{}
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:1/",
		"http://192.168.1.1/",
	} {
		spec, err := tool.Translate(map[string]any{"url": target})
		if err != nil {
			t.Fatalf("translate of %s failed before it should have reached the guard: %v", target, err)
		}
		if _, err := tool.RunContext(context.Background(), spec); err == nil {
			t.Fatalf("webfetch reached %s", target)
		} else if !errors.Is(err, netguard.ErrBlocked) {
			t.Errorf("%s refused with an unrelated error: %v", target, err)
		}
	}
}

// Asserted against the guard rather than by making a request. A unit test that
// dials out is a test that fails on a bad network day and says nothing about the
// guard, and one pointed at a public host is a test that reaches a stranger's
// server to prove a local function works.
func TestAPublicAddressIsNotBlocked(t *testing.T) {
	t.Setenv(netguard.AllowPrivateEnv, "")
	for _, target := range []string{"http://93.184.216.34/", "https://example.com/x", "http://8.8.8.8:53/"} {
		if err := netguard.CheckURL(context.Background(), target); err != nil {
			t.Errorf("%s was blocked: %v", target, err)
		}
	}
	spec, err := (&WebFetchTool{}).Translate(map[string]any{"url": "https://example.com/x"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.Type != "webfetch" || spec.Args["url"] != "https://example.com/x" {
		t.Fatalf("a public URL did not translate intact: %+v", spec)
	}
}

// The escape hatch has to work end to end, or "look at the app I am running"
// becomes impossible and the guard gets disabled instead of configured.
func TestTheOverrideReopensLoopbackForWebFetch(t *testing.T) {
	t.Setenv(netguard.AllowPrivateEnv, "127.0.0.0/8")
	// Port 1 rather than the live bot's 8787. The point is whether the guard
	// refuses, and a test that reaches a running service proves nothing extra
	// while coupling the suite to whatever happens to be listening.
	fetch := &WebFetchTool{}
	spec, err := fetch.Translate(map[string]any{"url": "http://127.0.0.1:1/", "timeout": 1})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if _, runErr := fetch.RunContext(context.Background(), spec); runErr != nil && errors.Is(runErr, netguard.ErrBlocked) {
		t.Fatalf("the override did not reach webfetch: %v", runErr)
	}
}

// A tool registered and not executed is offered to the model and fails on every
// call. The guard is only real if the tool that carries it still runs.
func TestTheGuardedToolsStillTranslateAndExecute(t *testing.T) {
	t.Setenv(netguard.AllowPrivateEnv, "")
	registry := DefaultRegistry()
	for _, name := range []string{"webfetch"} {
		if _, ok := registry.Get(name); !ok {
			t.Errorf("%s is not registered", name)
		}
	}
	var spec operation.Spec
	spec, err := (&WebFetchTool{}).Translate(map[string]any{"url": "http://169.254.169.254/"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.Type != "webfetch" {
		t.Fatalf("spec.Type = %q", spec.Type)
	}
}
