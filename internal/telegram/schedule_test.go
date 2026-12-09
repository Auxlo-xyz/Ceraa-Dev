package telegram

import (
	"path/filepath"
	"testing"

	"ceraa/internal/config"
)

// A tool the agent cannot reach is the same as no tool. The scheduler runs
// only in this daemon, so the registration must happen here.
func TestTelegramRegistryOffersSelfScheduling(t *testing.T) {
	cfg := &config.Config{SchedulerFile: filepath.Join(t.TempDir(), "scheduler.json")}
	registry := telegramRegistry(cfg, "u")
	if _, ok := registry.Get("schedule"); !ok {
		t.Fatal("the schedule tool is not registered, so the agent cannot schedule its own follow-ups")
	}
}
