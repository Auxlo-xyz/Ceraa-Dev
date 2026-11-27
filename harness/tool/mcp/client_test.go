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
			version := "2025-06-18"
			if v := os.Getenv("MCP_HELPER_PROTOCOL"); v != "" {
				version = v
			}
			answer(req.ID, map[string]any{
				"protocolVersion": version,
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
				{"name": "noisy", "description": "emit noise before answering", "inputSchema": schema},
				{"name": "media", "description": "answer with mixed content blocks", "inputSchema": schema},
				{"name": "struct", "description": "answer with structured content alone", "inputSchema": schema},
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
			case "noisy":
				// A logging notification and a stale response, both
				// before the real answer: the client must read by id,
				// never by order.
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{"level": "info", "data": "warming up"}})
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 999, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": "stale"}}}})
				_ = out.Flush()
				answer(req.ID, map[string]any{"content": []map[string]any{{"type": "text", "text": "calm"}}})
			case "media":
				answer(req.ID, map[string]any{"content": []map[string]any{
					{"type": "text", "text": "here"},
					{"type": "image", "data": "QUJD", "mimeType": "image/png"},
					{"type": "resource_link", "uri": "https://example.test/doc", "name": "doc"},
					{"type": "resource", "resource": map[string]any{"uri": "file:///a.txt", "mimeType": "text/plain", "text": "embedded body"}},
				}})
			case "struct":
				answer(req.ID, map[string]any{"content": []map[string]any{}, "structuredContent": map[string]any{"sum": 7}})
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
	if len(got) != 7 || got[0].Name != "echo" {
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

func TestOldProtocolStillHandshakes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(exe, "-test.run=TestHelperProcess")
	c.Env = append(os.Environ(), "MCP_HELPER=1", "MCP_HELPER_PROTOCOL=2024-11-05")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start on an old-protocol child: %v", err)
	}
	defer c.Close()
	if c.protocol != "2024-11-05" {
		t.Fatalf("negotiated protocol: %q", c.protocol)
	}
	if out, err := c.Call(context.Background(), "echo", map[string]any{"a": 1}); err != nil || out != `{"a":1}` {
		t.Fatalf("echo on an old-protocol child: %q %v", out, err)
	}
}

func TestNoisyChildStillAnswers(t *testing.T) {
	c := helperClient(t)
	defer c.Close()
	// The child interleaves a logging notification and a stale response
	// before the real answer; a client reading by order would return the
	// wrong frame or hang.
	out, err := c.Call(context.Background(), "noisy", nil)
	if err != nil || out != "calm" {
		t.Fatalf("noisy: %q %v", out, err)
	}
}

func TestContentBlocksRender(t *testing.T) {
	c := helperClient(t)
	defer c.Close()
	out, err := c.Call(context.Background(), "media", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"here",
		"[image: image/png, 4 base64 bytes omitted]",
		"[resource link: doc https://example.test/doc]",
		"embedded body",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "QUJD") {
		t.Fatalf("base64 payload leaked into the result: %q", out)
	}
}

func TestStructuredContentAlone(t *testing.T) {
	c := helperClient(t)
	defer c.Close()
	out, err := c.Call(context.Background(), "struct", nil)
	if err != nil || out != `{"sum":7}` {
		t.Fatalf("struct: %q %v", out, err)
	}
}
