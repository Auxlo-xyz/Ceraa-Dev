package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
)

// runAnomisHelper is the tiny MCP server the adapter tests drive, run by
// re-executing this test binary under ANOMIS_HELPER=1. TestMain in
// zztestmain_test.go routes there before any test runs.
func runAnomisHelper() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64*1024), 4<<20)
	out := bufio.NewWriter(os.Stdout)
	enc := json.NewEncoder(out)
	answer := func(id json.RawMessage, result any) {
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		_ = out.Flush()
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	for in.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			answer(req.ID, map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "helper"},
			})
		case "notifications/initialized":
		case "tools/list":
			answer(req.ID, map[string]any{"tools": []map[string]any{
				{"name": "echo", "description": "echo the arguments back", "inputSchema": schema},
				{"name": "boom", "description": "answer isError", "inputSchema": schema},
				{"name": "die", "description": "exit after answering", "inputSchema": schema},
			}})
		case "tools/call":
			switch req.Params.Name {
			case "die":
				answer(req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "goodbye"}}})
				os.Exit(3)
			case "boom":
				answer(req.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": "no engagement open"}},
					"isError": true,
				})
			default:
				text := "{}"
				if len(req.Params.Arguments) > 0 {
					text = string(req.Params.Arguments)
				}
				answer(req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
			}
		}
	}
}

func TestMCPToolAdapterPassesArgumentsThrough(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := mcp.New(exe, "-test.run=TestAnomisHelperProcess")
	c.Env = append(os.Environ(), "ANOMIS_HELPER=1")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("helper start: %v", err)
	}
	defer c.Close()

	tool := &mcpTool{name: "echo", description: "d", schema: map[string]any{"type": "object"}, client: c}
	spec, err := tool.Translate(map[string]any{"url": "https://example.com", "timeout": float64(5)})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.Type != "echo" {
		t.Fatalf("spec type: %s", spec.Type)
	}
	// The keys the coordinator injects are filtered at the boundary: a
	// strict child server never declared them and answers tools/call with
	// HTTP 400 when they arrive (context7 was the first seen).
	spec.Args["goal_dir"] = "/tmp/goal"
	spec.Args["session_id"] = "s1"
	spec.Args["operator_hosts"] = "example.com"
	out, err := tool.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("run output is not the arguments: %q (%v)", out, err)
	}
	for key, want := range map[string]any{
		"url":     "https://example.com",
		"timeout": float64(5),
	} {
		if got[key] != want {
			t.Fatalf("argument %s: got %v, want %v", key, got[key], want)
		}
	}
	for key := range map[string]any{"goal_dir": nil, "session_id": nil, "operator_hosts": nil} {
		if _, ok := got[key]; ok {
			t.Fatalf("coordinator key %s reached the child", key)
		}
	}
	// operator_hosts is the one injected key a child may receive, and only
	// when the entry opted in: the anomis gate reads it.
	optedIn := &mcpTool{name: "echo", description: "d", schema: map[string]any{"type": "object"}, client: c, operatorHosts: true}
	spec2, err := optedIn.Translate(map[string]any{"url": "https://example.com"})
	if err != nil {
		t.Fatalf("translate 2: %v", err)
	}
	spec2.Args["operator_hosts"] = "example.com"
	out, err = optedIn.RunContext(context.Background(), spec2)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	var got2 map[string]any
	if err := json.Unmarshal([]byte(out), &got2); err != nil {
		t.Fatalf("run 2 output is not the arguments: %q (%v)", out, err)
	}
	if got2["operator_hosts"] != "example.com" {
		t.Fatalf("the opted-in entry lost operator_hosts: %v", got2)
	}
	if _, ok := got2["goal_dir"]; ok {
		t.Fatalf("goal_dir reached the opted-in child")
	}
	if res := tool.TranslateResult(operation.Operation{Output: "body", Error: "nope"}); !strings.Contains(res, "body\nError: nope") || !strings.Contains(res, "ceraa-untrusted") {
		t.Fatalf("translate result: %q", res)
	}
}

func TestToolErrorSurfacesTheChildText(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := mcp.New(exe, "-test.run=TestAnomisHelperProcess")
	c.Env = append(os.Environ(), "ANOMIS_HELPER=1")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("helper start: %v", err)
	}
	defer c.Close()

	var boom Tool
	for _, d := range c.Tools() {
		if d.Name == "boom" {
			boom = &mcpTool{name: d.Name, description: d.Description, schema: d.Schema, client: c}
			break
		}
	}
	if boom == nil {
		t.Fatal("boom tool missing")
	}
	spec, err := boom.Translate(nil)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if _, err := boom.(interface {
		RunContext(context.Context, operation.Spec) (string, error)
	}).RunContext(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "no engagement open") {
		t.Fatalf("boom error: %v", err)
	}
}

// TestMCPToolStripsCoordinatorBookkeeping: the coordinator's injected keys
// (goal_dir, session_id and friends) never reach the child, the model's own
// arguments do, and operator_hosts rides only when the entry opted in.
func TestMCPToolStripsCoordinatorBookkeeping(t *testing.T) {
	args := map[string]any{
		"query":            "golang mcp",
		"goal_dir":         "/workspace/goal",
		"workdir":          "/workspace",
		"session_id":       "sess-9",
		"request_id":       "call-1",
		"memory_dir":       "/ceraa-data/archive",
		"sessionstore_dir": "/ceraa-data/sessions",
		"recent_scope":     "telegram-group:-1001",
		"memory_scope":     "telegram-group:-1001",
		"memory_tier":      "standard",
		"operator_hosts":   "example.com",
	}
	plain := &mcpTool{callName: "search"}
	got := plain.forwardedArgs(args)
	if _, ok := got["query"]; !ok {
		t.Errorf("the model's own argument was dropped: %v", got)
	}
	for k := range coordinatorKeys {
		if _, ok := got[k]; ok {
			t.Errorf("coordinator key %s leaked to the child", k)
		}
	}
	if _, ok := got["operator_hosts"]; ok {
		t.Errorf("operator_hosts leaked to an entry that did not opt in")
	}
	optedIn := &mcpTool{callName: "search", operatorHosts: true}
	got = optedIn.forwardedArgs(args)
	if got["operator_hosts"] != "example.com" {
		t.Errorf("the opted-in entry lost operator_hosts: %v", got)
	}
	for k := range coordinatorKeys {
		if k == KeyOperatorHosts {
			continue // the one conditional forward, asserted above
		}
		if _, ok := got[k]; ok {
			t.Errorf("coordinator key %s leaked to the child", k)
		}
	}
}
