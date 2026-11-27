package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// endpointServer is a stand-in remote mcp endpoint: POST only, JSON-RPC
// answers, a session id granted on initialize, and calls answered over a
// server-sent event stream that stays open a moment after the answer. It
// records the headers it saw so the tests can pin auth and session
// propagation.
func endpointServer(t *testing.T, wantAuth string) (*httptest.Server, func() (string, string)) {
	t.Helper()
	var mu sync.Mutex
	var sawAuth, sawSession string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		sawAuth = r.Header.Get("Authorization")
		sawSession = r.Header.Get("MCP-Session-Id")
		mu.Unlock()
		if wantAuth != "" && sawAuth != "Bearer "+wantAuth {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "bad credentials"})
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(raw, &req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		write := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = w.Write(b)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("MCP-Session-Id", "sess-42")
			w.Header().Set("Content-Type", "application/json")
			write(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "endpoint", "version": "1.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
				"tools": []map[string]any{
					{"name": "echo", "description": "echo the arguments back", "inputSchema": map[string]any{"type": "object"}},
				},
			}})
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			result, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "text", "text": "endpoint hello"}}})
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":" + string(result) + "}\n\n"))
			flusher.Flush()
			time.Sleep(200 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	read := func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return sawAuth, sawSession
	}
	return srv, read
}

// TestHTTPEndpointHandshakeAndCall: initialize over JSON, the session id
// granted on initialize riding on every later request, the credentials on
// every request, and a call answered through an event stream whose end the
// client does not wait for.
func TestHTTPEndpointHandshakeAndCall(t *testing.T) {
	srv, read := endpointServer(t, "tok-9")
	hdr := map[string][]string{"Authorization": {"Bearer tok-9"}}
	c := NewHTTP(srv.URL, hdr)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer c.Close()
	defs := c.Tools()
	if len(defs) != 1 || defs[0].Name != "echo" {
		t.Fatalf("tools: %+v", defs)
	}
	out, err := c.Call(ctx, "echo", map[string]any{"a": 1})
	if err != nil || !strings.Contains(out, "endpoint hello") {
		t.Fatalf("call: %q %v", out, err)
	}
	if auth, session := read(); auth != "Bearer tok-9" || session != "sess-42" {
		t.Fatalf("headers seen: auth=%q session=%q", auth, session)
	}
}

// TestHTTPEndpointWantsAuth: a 401 from the endpoint names itself and what
// it means, instead of surfacing as a bare handshake failure.
func TestHTTPEndpointWantsAuth(t *testing.T) {
	srv, _ := endpointServer(t, "tok-9")
	c := NewHTTP(srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := c.Start(ctx)
	if err == nil {
		c.Close()
		t.Fatal("an unauthenticated handshake succeeded")
	}
	if !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("error: %v", err)
	}
}
