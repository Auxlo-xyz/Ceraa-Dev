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
// re-executing this test binary under CERAA_ANOMIS_HELPER=1. TestMain in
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
	c.Env = append(os.Environ(), "CERAA_ANOMIS_HELPER=1")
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
	// The keys the coordinator injects ride along untouched.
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
		"url":            "https://example.com",
		"timeout":        float64(5),
		"goal_dir":       "/tmp/goal",
		"session_id":     "s1",
		"operator_hosts": "example.com",
	} {
		if got[key] != want {
			t.Fatalf("argument %s: got %v, want %v", key, got[key], want)
		}
	}
	if res := tool.TranslateResult(operation.Operation{Output: "body", Error: "nope"}); res != "body\nError: nope" {
		t.Fatalf("translate result: %q", res)
	}
}

func TestToolErrorSurfacesTheChildText(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := mcp.New(exe, "-test.run=TestAnomisHelperProcess")
	c.Env = append(os.Environ(), "CERAA_ANOMIS_HELPER=1")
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
