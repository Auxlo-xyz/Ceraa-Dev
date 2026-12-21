package scheduler

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// Completion is only valid from running: a late or duplicate callback
// cannot flip a recorded outcome, and an unclaimed job cannot complete.
func TestCompleteOnlyFromRunning(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.January, 2, 3, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return base }
	if err := store.Add(Job{ID: "job", Interval: time.Minute, NextRunAt: base}); err != nil {
		t.Fatal(err)
	}
	if err := store.Complete("job", StatusSuccess, ""); !errors.Is(err, ErrAttemptConflict) {
		t.Fatalf("complete before claim = %v, want attempt conflict", err)
	}
	claimed, _, err := store.Claim("job", base)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteAttempt("job", claimed.AttemptID, StatusError, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteAttempt("job", claimed.AttemptID, StatusSuccess, ""); !errors.Is(err, ErrAttemptConflict) {
		t.Fatalf("duplicate completion = %v, want attempt conflict", err)
	}
	job, err := store.Get("job")
	if err != nil {
		t.Fatal(err)
	}
	if job.LastStatus != StatusError {
		t.Fatalf("recorded outcome flipped to %s", job.LastStatus)
	}
}
