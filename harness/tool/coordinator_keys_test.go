package tool

import "testing"

// No coordinator key reaches a config MCP child on either face:
// direct name.tool and deferred mcp_use converge on forwardedArgs,
// and the filter list is the same shared list injection stamps by.
func TestNoCoordinatorKeyReachesMCPChildEitherFace(t *testing.T) {
	args := map[string]any{"text": "hello"}
	for _, k := range CoordinatorKeys {
		args[k] = "secret-bookkeeping"
	}
	// Direct face.
	direct := &mcpTool{name: "plug.echo", callName: "echo"}
	got := direct.forwardedArgs(args)
	if got["text"] != "hello" {
		t.Fatalf("model argument dropped: %v", got)
	}
	for _, k := range CoordinatorKeys {
		if _, ok := got[k]; ok {
			t.Fatalf("direct face leaked coordinator key %s", k)
		}
	}
	// Deferred face: mcp_use resolves to the same tool and spec
	// shape, then the same forwarding filter applies.
	setMcpComps(t, searchComp())
	spec, err := mcpCallTranslate("plug", "echo", map[string]any{"text": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range CoordinatorKeys {
		spec.Args[k] = "secret-bookkeeping"
	}
	got = direct.forwardedArgs(spec.Args)
	for _, k := range CoordinatorKeys {
		if _, ok := got[k]; ok {
			t.Fatalf("deferred face leaked coordinator key %s", k)
		}
	}
	// The three keys that once leaked are named in the shared list.
	for _, k := range []string{"sessionstore_dir", "recent_scope", "memory_scope"} {
		if !IsCoordinatorKey(k) {
			t.Fatalf("%s missing from shared coordinator keys", k)
		}
	}
}
