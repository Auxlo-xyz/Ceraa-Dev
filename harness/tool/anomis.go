package tool

// anomis.go: the shared adapter for one MCP child's tool set. The config-
// plugin loader (plugins.go) wraps every child tool in mcpTool: a config
// plugin registers under name.tool with the child's own name carried in
// callName, so two plugins serving the same tool cannot collide and the
// child still gets the name it knows. The Anomis CLI's security set reaches
// Ceraa through that loader as an opt-in plugin entry; nothing auto-
// registers into the native catalogue.
//
// The scope gate, the rate budget and the receipt trail stay inside the
// child: anomis enforces them itself, exactly as the CLI does.

import (
	"context"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
)

// mcpTool is one name a serve child serves, wired into the registry. The
// config-plugin loader registers under name.tool with the child's own name carried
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
	return outputWithErrors(op)
}

// RunContext forwards the call over the protocol. The coordinator injects its
// bookkeeping keys (goal_dir, session_id and friends) into spec.Args, and
// they ride along untouched: the child's own gate reads operator_hosts the
// same way the retired inbuilt set did, and it ignores the rest.
func (t *mcpTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	return t.client.Call(ctx, t.call(), spec.Args)
}
