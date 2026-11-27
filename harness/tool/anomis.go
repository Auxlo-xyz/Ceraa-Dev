package tool

// anomis.go: the security and recon set as plugin tools. The implementations
// live in the anomis CLI; when its serve companion is reachable this spawns
// it, reads its tool list, and registers every name it serves (probe,
// scan_secrets, engage and friends) so the model calls them with typed
// arguments and reads structured results instead of composing bash lines.
// The scope gate, the rate budget and the receipt trail stay inside the
// child: anomis enforces them itself, exactly as the CLI does.
//
// Without the companion the tools simply do not register and the bash route
// remains the fallback, so a box that never got anomis behaves as it did.

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
	"ceraa/internal/provision"
)

// anomisRetry bounds how often a failed companion spawn is retried. A binary
// that lands on disk mid-flight is picked up without waiting for a restart,
// and a box without anomis pays one cheap probe per interval, not one per
// registry build.
const anomisRetry = time.Minute

// anomisStartBudget bounds the spawn and handshake of one child.
const anomisStartBudget = 30 * time.Second

var (
	anomisMu         sync.Mutex
	anomisClient     *mcp.Client
	anomisToolsCache []Tool
	anomisFailedAt   time.Time
)

// anomisSpawn builds the client the tools drive; a test replaces it.
var anomisSpawn = func() (*mcp.Client, error) {
	if !provision.EnsureAnomis() {
		return nil, fmt.Errorf("the anomis companion is not available")
	}
	bin, err := exec.LookPath("anomis")
	if err != nil {
		return nil, fmt.Errorf("the anomis companion is not on PATH: %w", err)
	}
	return mcp.New(bin, "serve"), nil
}

// AnomisTools returns the security and recon set driven through the anomis
// serve companion, or nil when the companion is unavailable. The first caller
// spawns the child and shakes hands; later callers reuse it for the life of
// the process.
func AnomisTools() []Tool {
	anomisMu.Lock()
	defer anomisMu.Unlock()
	if anomisClient != nil {
		return anomisToolsCache
	}
	if !anomisFailedAt.IsZero() && time.Since(anomisFailedAt) < anomisRetry {
		return nil
	}
	client, err := anomisSpawn()
	if err != nil {
		anomisFailedAt = time.Now()
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), anomisStartBudget)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		anomisFailedAt = time.Now()
		return nil
	}
	defs := client.Tools()
	if len(defs) == 0 {
		_ = client.Close()
		anomisFailedAt = time.Now()
		return nil
	}
	tools := make([]Tool, 0, len(defs))
	for _, d := range defs {
		tools = append(tools, &mcpTool{name: d.Name, description: d.Description, schema: d.Schema, client: client})
	}
	anomisClient = client
	anomisToolsCache = tools
	return tools
}

// mcpTool is one name a serve child serves, wired into the registry. The
// anomis builtin registers its tools under the names the child serves; a
// config plugin registers under name.tool with the child's own name carried
// in callName, so two plugins serving the same tool cannot collide and the
// child still gets the name it knows.
type mcpTool struct {
	name        string
	callName    string
	description string
	schema      map[string]any
	client      *mcp.Client
	deferred    bool
}

// call is the name the protocol call carries: the child's own tool name.
func (t *mcpTool) call() string {
	if t.callName != "" {
		return t.callName
	}
	return t.name
}

// Deferred reports whether the tool waits outside the model's catalogue:
// discoverable through plugin_search and callable through plugin_call, so
// the tools array never carries it.
func (t *mcpTool) Deferred() bool { return t.deferred }

func (t *mcpTool) Name() string           { return t.name }
func (t *mcpTool) Description() string    { return t.description }
func (t *mcpTool) Schema() map[string]any { return t.schema }

// Translate passes the model's arguments through unchanged: the schema the
// catalogue showed is the child's own, the coordinator validated against it,
// and the child's Translate does the real work. Spec.Type is this tool's own
// name so the runner resolves the operation back to this adapter.
func (t *mcpTool) Translate(args map[string]any) (operation.Spec, error) {
	if args == nil {
		args = map[string]any{}
	}
	return operation.Spec{Type: t.name, Args: args}, nil
}

func (t *mcpTool) TranslateResult(op operation.Operation) string {
	var parts []string
	if op.Output != "" {
		parts = append(parts, op.Output)
	}
	if op.Error != "" {
		parts = append(parts, "Error: "+op.Error)
	}
	return strings.Join(parts, "\n")
}

// RunContext forwards the call over the protocol. The coordinator injects its
// bookkeeping keys (goal_dir, session_id and friends) into spec.Args, and
// they ride along untouched: the child's own gate reads operator_hosts the
// same way the retired inbuilt set did, and it ignores the rest.
func (t *mcpTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	return t.client.Call(ctx, t.call(), spec.Args)
}
