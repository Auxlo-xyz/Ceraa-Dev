package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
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

// resetAnomisState leaves the package state as the TestMain stub set it.
func resetAnomisState(t *testing.T) {
	t.Helper()
	anomisMu.Lock()
	defer anomisMu.Unlock()
	if anomisClient != nil {
		_ = anomisClient.Close()
	}
	anomisClient = nil
	anomisToolsCache = nil
	anomisFailedAt = time.Time{}
	anomisSpawn = func() (*mcp.Client, error) {
		return nil, fmt.Errorf("no anomis companion in tests")
	}
}

// anomisSpawnOverride points the spawn seam at the helper server.
func anomisSpawnOverride(calls *int) func() (*mcp.Client, error) {
	return func() (*mcp.Client, error) {
		*calls++
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		c := mcp.New(exe, "-test.run=TestAnomisHelperProcess")
		c.Env = append(os.Environ(), "CERAA_ANOMIS_HELPER=1")
		return c, nil
	}
}

func TestMCPToolAdapterPassesArgumentsThrough(t *testing.T) {
	resetAnomisState(t)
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

func TestAnomisToolsCachesAndRetries(t *testing.T) {
	resetAnomisState(t)
	calls := 0
	anomisSpawn = anomisSpawnOverride(&calls)

	tools := AnomisTools()
	if len(tools) != 3 {
		t.Fatalf("tools: %d", len(tools))
	}
	if calls != 1 {
		t.Fatalf("spawn calls after first: %d", calls)
	}
	again := AnomisTools()
	if len(again) != 3 || again[0] != tools[0] {
		t.Fatalf("second call did not reuse the cache")
	}
	if calls != 1 {
		t.Fatalf("spawn calls after second: %d", calls)
	}

	// A failure inside the retry window is not retried.
	anomisMu.Lock()
	anomisClient = nil
	anomisToolsCache = nil
	anomisFailedAt = time.Now()
	anomisMu.Unlock()
	if got := AnomisTools(); got != nil {
		t.Fatalf("inside the retry window: %+v", got)
	}
	if calls != 1 {
		t.Fatalf("spawn calls inside retry window: %d", calls)
	}

	// Past the window it spawns again.
	anomisMu.Lock()
	anomisFailedAt = time.Now().Add(-2 * anomisRetry)
	anomisMu.Unlock()
	if got := AnomisTools(); len(got) != 3 {
		t.Fatalf("after the retry window: %d tools", len(got))
	}
	if calls != 2 {
		t.Fatalf("spawn calls after retry: %d", calls)
	}

	// A spawn that fails reports no tools.
	resetAnomisState(t)
	if got := AnomisTools(); got != nil {
		t.Fatalf("failing spawn: %+v", got)
	}
}

func TestDefaultRegistryRegistersAnomisTools(t *testing.T) {
	resetAnomisState(t)
	calls := 0
	anomisSpawn = anomisSpawnOverride(&calls)
	reg := DefaultRegistry()
	for _, name := range []string{"echo", "boom", "die", "bash", "read"} {
		if _, ok := reg.Get(name); !ok {
			t.Fatalf("%s missing from the registry", name)
		}
	}
}

func TestNoAnomisWhenCompanionMissing(t *testing.T) {
	resetAnomisState(t)
	reg := DefaultRegistry()
	for _, name := range []string{"probe", "scan_secrets", "engage"} {
		if _, ok := reg.Get(name); ok {
			t.Fatalf("%s registered without a companion", name)
		}
	}
	if _, ok := reg.Get("bash"); !ok {
		t.Fatal("bash missing from the registry")
	}
}

func TestToolErrorSurfacesTheChildText(t *testing.T) {
	resetAnomisState(t)
	calls := 0
	anomisSpawn = anomisSpawnOverride(&calls)
	tools := AnomisTools()
	var boom Tool
	for _, tool := range tools {
		if tool.Name() == "boom" {
			boom = tool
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
