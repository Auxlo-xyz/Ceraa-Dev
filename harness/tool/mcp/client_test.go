package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain turns this test binary into a tiny MCP server when the helper
// environment is set, so the client tests and the anomis adapter tests in
// the tool package have a child to talk to.
func TestMain(m *testing.M) {
	if os.Getenv("MCP_HELPER") == "1" {
		runHelper()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runHelper() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64*1024), 4<<20)
	out := bufio.NewWriter(os.Stdout)
	enc := json.NewEncoder(out)
	answer := func(id json.RawMessage, result any) {
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		_ = out.Flush()
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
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
				{"name": "refuse", "description": "answer a protocol error", "inputSchema": schema},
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
			case "refuse":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "child refused"}})
				_ = out.Flush()
			default:
				text := "{}"
				if len(req.Params.Arguments) > 0 {
					text = string(req.Params.Arguments)
				}
				answer(req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
			}
		default:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			_ = out.Flush()
		}
	}
}

func helperClient(t *testing.T) *Client {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(exe, "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "MCP_HELPER=1")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("helper start: %v", err)
	}
	return c
}

func TestHandshakeListsAndCalls(t *testing.T) {
	c := helperClient(t)
	defer c.Close()
	got := c.Tools()
	if len(got) != 4 || got[0].Name != "echo" {
		t.Fatalf("tool list: %+v", got)
	}
	out, err := c.Call(context.Background(), "echo", map[string]any{"a": float64(1)})
	if err != nil || out != `{"a":1}` {
		t.Fatalf("echo: %q %v", out, err)
	}
	if _, err := c.Call(context.Background(), "boom", nil); err == nil || !strings.Contains(err.Error(), "no engagement open") {
		t.Fatalf("boom: %v", err)
	}
	if _, err := c.Call(context.Background(), "refuse", nil); err == nil || !strings.Contains(err.Error(), "child refused") {
		t.Fatalf("refuse: %v", err)
	}
}

func TestChildDeathRestartsOnNextCall(t *testing.T) {
	c := helperClient(t)
	defer c.Close()
	out, err := c.Call(context.Background(), "die", nil)
	if err != nil || out != "goodbye" {
		t.Fatalf("die: %q %v", out, err)
	}
	// The child is gone; the next call notices and fails rather than
	// pretending.
	if _, err := c.Call(context.Background(), "echo", nil); err == nil {
		t.Fatal("expected the first call after the child died to fail")
	}
	// The one after that restarts the child and works.
	out, err = c.Call(context.Background(), "echo", map[string]any{"b": float64(2)})
	if err != nil || out != `{"b":2}` {
		t.Fatalf("echo after restart: %q %v", out, err)
	}
}
