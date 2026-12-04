package telegram

import (
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func timedRun(start time.Time, took time.Duration, output int) sessionstore.Run {
	return sessionstore.Run{
		CreatedAt: start,
		UpdatedAt: start.Add(took),
		Usage:     llm.UsageInfo{OutputTokens: output},
	}
}

// A rate is only honest over runs that carry both ends of their duration: an
// untimed run's tokens must not inflate it.
func TestMeasureThroughputSkipsUntimedRuns(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	runs := []sessionstore.Run{
		timedRun(start, 10*time.Second, 100),
		timedRun(start.Add(time.Minute), 5*time.Second, 50),
		{CreatedAt: start, Usage: llm.UsageInfo{OutputTokens: 999}},   // never finished
		{UpdatedAt: start, Usage: llm.UsageInfo{OutputTokens: 999}},   // never started
		timedRun(start, 0, 999),                                      // zero duration
	}
	got := measureThroughput(runs)
	if got.Runs != 2 {
		t.Fatalf("Runs = %d, want 2", got.Runs)
	}
	if got.Output != 150 {
		t.Fatalf("Output = %d, want 150", got.Output)
	}
	if got.Seconds != 15 {
		t.Fatalf("Seconds = %v, want 15", got.Seconds)
	}
	if rate := got.Rate(); rate != 10 {
		t.Fatalf("Rate = %v, want 10", rate)
	}
}

func TestThroughputRateIsZeroWithoutTime(t *testing.T) {
	if rate := (throughput{Output: 100}).Rate(); rate != 0 {
		t.Fatalf("Rate = %v, want 0", rate)
	}
	if got := humanRate(throughput{}); got != "unavailable" {
		t.Fatalf("humanRate = %q", got)
	}
}

func TestHumanRateAndSeconds(t *testing.T) {
	tp := throughput{Runs: 1, Output: 123, Seconds: 10}
	if got := humanRate(tp); got != "12.3 t/s" {
		t.Fatalf("humanRate = %q", got)
	}
	if got := humanSeconds(90); got != "1m30s" {
		t.Fatalf("humanSeconds = %q", got)
	}
}
