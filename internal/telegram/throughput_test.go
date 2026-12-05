package telegram

import (
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// timedRequest is one request with a decode window of took and a trusted
// token split.
func timedRequest(start time.Time, took time.Duration, output, reasoning int) llm.RequestTokenBreakdown {
	return llm.RequestTokenBreakdown{
		FirstTokenAt:    start,
		StreamedAt:      start.Add(took),
		OutputTokens:    output,
		ReasoningTokens: reasoning,
	}
}

func timedRun(reqs ...llm.RequestTokenBreakdown) sessionstore.Run {
	return sessionstore.Run{RequestBreakdown: reqs}
}

// A rate is only honest over runs whose every request carries both ends of its
// window: one untimed request must drop the whole run, not inflate it.
func TestMeasureThroughputSkipsPartiallyTimedRuns(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	runs := []sessionstore.Run{
		timedRun(timedRequest(start, 10*time.Second, 100, 0)),
		timedRun(timedRequest(start, 5*time.Second, 40, 10)),
		timedRun( // second request never streamed
			timedRequest(start, 5*time.Second, 50, 0),
			llm.RequestTokenBreakdown{OutputTokens: 999},
		),
		timedRun(llm.RequestTokenBreakdown{OutputTokens: 999}), // untimed
		timedRun(timedRequest(start, 0, 999, 0)),               // zero window
		{},                                                     // pre-upgrade run, no breakdown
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

// Reasoning is generated output: leaving it out makes a reasoning model look
// slower than it decodes.
func TestMeasureThroughputCountsReasoning(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	got := measureThroughput([]sessionstore.Run{timedRun(timedRequest(start, 2*time.Second, 30, 10))})
	if got.Output != 40 {
		t.Fatalf("Output = %d, want 40", got.Output)
	}
	if rate := got.Rate(); rate != 20 {
		t.Fatalf("Rate = %v, want 20", rate)
	}
}

// Requests are summed before dividing, so a long request weighs more than a
// short one instead of the two rates averaging equally.
func TestMeasureThroughputWeightsByDuration(t *testing.T) {
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	got := measureThroughput([]sessionstore.Run{
		timedRun(timedRequest(start, 9*time.Second, 90, 0)),  // 10 t/s
		timedRun(timedRequest(start, 1*time.Second, 100, 0)), // 100 t/s
	})
	if rate := got.Rate(); rate != 19 {
		t.Fatalf("Rate = %v, want 19 (190 tokens / 10s)", rate)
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
