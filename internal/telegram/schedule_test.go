package telegram

import (
	"path/filepath"
	"testing"
	"time"

	"ceraa/internal/config"
)

// A tool the agent cannot reach is the same as no tool. The scheduler runs
// only in this daemon, so the registration must happen here.
func TestTelegramRegistryOffersSelfScheduling(t *testing.T) {
	cfg := &config.Config{SchedulerFile: filepath.Join(t.TempDir(), "scheduler.json")}
	registry := telegramRegistry(cfg, "u", 0, runActor{userID: 1})
	if _, ok := registry.Get("schedule"); !ok {
		t.Fatal("the schedule tool is not registered, so the agent cannot schedule its own follow-ups")
	}
}

// applyActivity mirrors the renderer's entry update: the first line opens the
// entry, a later line with the same call id moves its status and text.
func applyActivity(entry toolActivity, value string) toolActivity {
	a, ok := parseToolActivity(value)
	if !ok {
		return entry
	}
	if entry.label == "" {
		return a
	}
	entry.status = a.status
	if a.name != "" {
		entry.name = a.name
	}
	if a.detail != "" {
		entry.detail = a.detail
	}
	return entry
}

func TestScheduleToolRendersReadable(t *testing.T) {
	cases := []struct{ run, done, want string }{
		{"🔄 ·tool· Setting up a follow-up", "✓ ·tool· Follow-up set · at · 08:00 am UTC", "✓ <b>Follow-up set</b> 08:00 am UTC"},
		{"🔄 ·tool· Setting up a follow-up", "✕ ·tool· Setting up the follow-up failed", "✕ <b>Setting up the follow-up failed</b>"},
	}
	for _, c := range cases {
		entry := applyActivity(toolActivity{}, c.run)
		entry = applyActivity(entry, c.done)
		if got := formatToolActivity([]toolActivity{entry}); got != c.want {
			t.Errorf("run %q done %q = %q, want %q", c.run, c.done, got, c.want)
		}
	}
}

func TestScheduledTimeFromOutput(t *testing.T) {
	at := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	out := "Set. I will do \"probe\" once at 2026-12-09T08:00:00Z, next at " + at.Format(time.RFC3339) + ". Its id is job_x."
	want := at.Local().Format("03:04 pm MST")
	if got := scheduledTimeFromOutput(out); got != want {
		t.Errorf("scheduledTimeFromOutput = %q, want %q", got, want)
	}
	if got := scheduledTimeFromOutput("no time here"); got != "" {
		t.Errorf("unexpected time from a line without one: %q", got)
	}
}
