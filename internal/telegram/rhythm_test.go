package telegram

import (
	"strings"
	"testing"

	"ceraa/harness/scheduler"
	"ceraa/internal/metrics"
)

func TestRhythmJobDetectionAndParsing(t *testing.T) {
	if kind, ok := isRhythmJob(scheduler.Job{ID: "rhythm-evening"}); !ok || kind != metrics.RhythmEvening {
		t.Fatalf("rhythm job detection = %q %v", kind, ok)
	}
	if _, ok := isRhythmJob(scheduler.Job{ID: "daily-report"}); ok {
		t.Fatal("ordinary job read as rhythm")
	}
	cfg := parseRhythmArgs([]string{"morning,mistake", "Africa/Lagos"}, metrics.DefaultRhythm(), 42)
	if !cfg.Enabled[metrics.RhythmMorning] || !cfg.Enabled[metrics.RhythmMistake] ||
		cfg.Enabled[metrics.RhythmEvening] || cfg.Timezone != "Africa/Lagos" {
		t.Fatalf("parsed rhythm = %+v", cfg)
	}
	off := parseRhythmArgs([]string{"none"}, cfg, 42)
	if off.AnyEnabled() {
		t.Fatalf("none left rhythm on: %+v", off)
	}
	plan := metrics.RhythmPlan{Config: cfg}
	text := rhythmStatusText(plan)
	for _, want := range []string{"morning: on", "evening: off", "Quiet hours", "go to you only"} {
		if !strings.Contains(text, want) {
			t.Fatalf("status missing %q:\n%s", want, text)
		}
	}
}
