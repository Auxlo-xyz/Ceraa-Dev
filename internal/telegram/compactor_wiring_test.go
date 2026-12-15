package telegram

import (
	"path/filepath"
	"testing"

	"ceraa/internal/config"
)

// The schedule tool is registered on this surface, so the compactor built
// here must know the scheduler store: without the wiring, a fold dropped
// the session's set jobs from context and the schedule-set block never
// landed where schedules exist.
func TestTelegramCompactorWiresSchedulerFile(t *testing.T) {
	isolateState(t)
	cfg := config.DefaultConfig()
	cfg.SessionFile = t.TempDir()
	cfg.SchedulerFile = filepath.Join(t.TempDir(), "scheduler.json")
	compactor := newCompactor(cfg, "codex", "sess")
	if compactor.SchedulerFile != cfg.SchedulerFile {
		t.Fatalf("compactor SchedulerFile = %q, want %q", compactor.SchedulerFile, cfg.SchedulerFile)
	}
}
