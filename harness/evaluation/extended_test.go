package evaluation

import (
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"
)

// The store records what a bare success flag hides: verifier pass/fail,
// thrash trips, compactions, ground-truth recall, wall clock and step
// horizon, plus an untrusted-telemetry flag, and the summary aggregates all
// of them into rates.
func TestStoreRecordsAndAggregatesRunQuality(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "eval.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	if err := store.Record(RunMetrics{
		ID: "r1", Success: true, Requests: 4, Steps: 6, CostKnown: true, Cost: 0.10,
		VerifierKnown: true, VerifierPass: true,
		ThrashTrips: 1, Compactions: 2, RecallKnown: true, RecallScore: 0.8,
		WallClockMS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Record(RunMetrics{
		ID: "r2", Success: false, Requests: 9, Steps: 14, CostKnown: true, Cost: 0.30,
		VerifierKnown: true, VerifierPass: false,
		ThrashTrips: 3, Untrusted: true,
		WallClockMS: 3000, RecordedAt: base.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].ThrashTrips != 1 || runs[1].Steps != 14 || !runs[1].Untrusted {
		t.Fatalf("round trip lost the extended fields: %+v", runs)
	}
	summary, err := store.Summary()
	if err != nil {
		t.Fatal(err)
	}
	if summary.VerifierKnownRuns != 2 || summary.VerifierPasses != 1 || summary.VerifierRate != 0.5 {
		t.Fatalf("verifier aggregation wrong: %+v", summary)
	}
	if summary.ThrashTrips != 4 || summary.ThrashRate != 2.0 || summary.Compactions != 2 {
		t.Fatalf("thrash/compaction aggregation wrong: %+v", summary)
	}
	if summary.RecallKnownRuns != 1 || summary.RecallAvg != 0.8 {
		t.Fatalf("recall aggregation wrong: %+v", summary)
	}
	if summary.UntrustedRuns != 1 {
		t.Fatalf("untrusted count wrong: %+v", summary)
	}
	if summary.Steps != 20 || summary.TotalWallClockMS != 4000 || summary.AvgWallClockMS != 2000 {
		t.Fatalf("horizon aggregation wrong: %+v", summary)
	}
	// The old fields keep their meaning: cost per task now lands on 2 runs.
	if summary.CostPerTask != 0.2 {
		t.Fatalf("cost per task = %v, want 0.2", summary.CostPerTask)
	}
}

// Corrupt counters are refused rather than recorded.
func TestStoreRejectsNegativeCounters(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "eval.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Record(RunMetrics{ID: "bad", ThrashTrips: -1}); err == nil {
		t.Fatal("negative thrash trips accepted")
	}
	if err := store.Record(RunMetrics{ID: "bad", WallClockMS: -5}); err == nil {
		t.Fatal("negative wall clock accepted")
	}
	if err := store.Record(RunMetrics{ID: "bad", RecallScore: math.Inf(1)}); err == nil {
		t.Fatal("non-finite recall accepted")
	}
}

// A verifier-only summary can be guarded: a candidate whose verifier rate
// drops below the baseline is refused even when raw success looks equal.
func TestGuardSeesVerifierRate(t *testing.T) {
	baseline := Summarize([]RunMetrics{
		{Success: true, VerifierKnown: true, VerifierPass: true},
		{Success: true, VerifierKnown: true, VerifierPass: true},
	})
	candidate := Summarize([]RunMetrics{
		{Success: true, VerifierKnown: true, VerifierPass: false},
		{Success: true, VerifierKnown: true, VerifierPass: true},
	})
	if baseline.VerifierRate != 1 || candidate.VerifierRate != 0.5 {
		t.Fatalf("verifier rates wrong: base %v cand %v", baseline.VerifierRate, candidate.VerifierRate)
	}
	if err := Guard(candidate, baseline, 1.0); err == nil || !errors.Is(err, ErrQualityBelowBaseline) {
		t.Fatalf("guard did not catch the verifier regression: %v", err)
	}
}
