package tui

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/tool"
	"ceraa/internal/config"
)

// Background delegation is global, terminal included. The TUI registry
// used to carry the subagent tool with no factory attached, so every
// delegation on this surface failed inert while Telegram and CLI worked.
func TestTUISessionWiresSubagentFactoryAndWaits(t *testing.T) {
	srv := stubProvider(t, func(int32) []string { return []string{"ok"} })
	dir := t.TempDir()
	t.Setenv("CERAA_DATA_DIR", filepath.Join(dir, "data"))
	cfg := &config.Config{
		SessionFile:    filepath.Join(dir, "sessions"),
		EvaluationFile: filepath.Join(dir, "evals.json"),
		ToolOutputDir:  filepath.Join(dir, "toolout"),
		SchedulerFile:  filepath.Join(dir, "scheduler.json"),
		LLM: config.LLMProvider{
			URL:    srv.URL,
			Model:  "stub/model",
			APIKey: "stub",
		},
	}
	var out strings.Builder
	s, err := NewSession(SessionOptions{
		Config:    cfg,
		Renderer:  NewRenderer(&out, Plain()),
		SessionID: "test-session",
		ReadLine:  func(string) (string, error) { return "n", nil },
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	reg, err := s.registry()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := reg.Get("subagent")
	if !ok {
		t.Fatal("the subagent tool is not registered")
	}
	taskTool, ok := entry.(*tool.TaskTool)
	if !ok {
		t.Fatalf("the subagent tool is %T, want *tool.TaskTool", entry)
	}
	if taskTool.Factory == nil {
		t.Error("TUI session left the subagent tool without a factory")
	}
	if taskTool.Deliver == nil {
		t.Error("coordinator left background delivery unwired for the TUI session")
	}
	recipe, _ := s.warmRecipeSnapshot()
	if !recipe.WaitForBackgroundTasks {
		t.Error("TUI runner does not wait for background reports; they would strand at the prompt")
	}
}
