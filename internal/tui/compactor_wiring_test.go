package tui

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/config"
)

// The compactor built for a TUI session must know the scheduler store, or
// a fold drops the session's set jobs from context: the schedule-set
// block was wired only on the one-shot CLI, the surface with no schedule
// tool.
func TestTUICompactorWiresSchedulerFile(t *testing.T) {
	srv := stubProvider(t, func(int32) []string { return []string{"ok"} })
	dir := t.TempDir()
	t.Setenv("CERAA_DATA_DIR", filepath.Join(dir, "data"))
	schedulerFile := filepath.Join(dir, "scheduler.json")
	cfg := &config.Config{
		SessionFile:    filepath.Join(dir, "sessions"),
		EvaluationFile: filepath.Join(dir, "evals.json"),
		ToolOutputDir:  filepath.Join(dir, "toolout"),
		SchedulerFile:  schedulerFile,
		LLM: config.LLMProvider{
			URL:    srv.URL,
			Model:  "stub/model",
			APIKey: "test",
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
	recipe, _ := s.warmRecipeSnapshot()
	if recipe.Compactor == nil {
		t.Fatal("session recipe carries no compactor")
	}
	if recipe.Compactor.SchedulerFile != schedulerFile {
		t.Fatalf("compactor SchedulerFile = %q, want %q", recipe.Compactor.SchedulerFile, schedulerFile)
	}
}
