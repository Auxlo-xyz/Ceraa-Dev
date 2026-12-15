package agent

import (
	"context"
	"testing"

	"ceraa/harness/tool"
	"ceraa/internal/config"
)

// A registered tool that cannot do anything is the failure this feature had in
// the CLI: the registry builds the subagent tool with no factory, and nothing in the
// CLI attached one, so every subagent call failed with "no factory is attached" --
// a tool the model can see and use that cannot do anything. Assert the wiring
// itself, not a whole run, so the check cannot fail for an unrelated reason.
func TestCLIWiresASubagentFactoryIntoItsRegistry(t *testing.T) {
	registry := tool.DefaultRegistryForUser("u")
	task, ok := registry.Get("subagent")
	if !ok {
		t.Fatal("the subagent tool is not registered")
	}
	wired, ok := task.(*tool.TaskTool)
	if !ok {
		t.Fatalf("the subagent tool is %T, want *tool.TaskTool", task)
	}
	if wired.Factory != nil {
		t.Fatal("a fresh registry already has a factory; the tool is meant to be inert until a run attaches one")
	}
	attachSubagents(context.Background(), registry, &config.Config{}, "u", config.LLMProvider{}, nil, nil, nil)
	if wired.Factory == nil {
		t.Error("attachSubagents left the CLI's subagent tool without a factory, so every subagent call would fail")
	}
	if wired.BaseContext == nil {
		t.Error("attachSubagents left background children without a hard-stop context")
	}
	if cfg := agentRunnerConfig(agentRunDeps{cfg: &config.Config{}}); !cfg.WaitForBackgroundTasks {
		t.Error("the CLI runner does not wait for background reports; a one-shot process would exit under them")
	}
}
