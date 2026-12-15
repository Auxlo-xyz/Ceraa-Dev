package telegram

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"ceraa/harness/scheduler"
)

// claimScheduled adds job due at base and claims it, the way the scheduler
// loop hands it to the callback, attempt id included.
func claimScheduled(t *testing.T, store *scheduler.Store, job scheduler.Job, base time.Time) scheduler.Job {
	t.Helper()
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimDue(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range claimed {
		if candidate.ID == job.ID {
			return candidate
		}
	}
	t.Fatalf("job %q was not claimed from %+v", job.ID, claimed)
	return scheduler.Job{}
}

func TestCronJobSurvivesFiringAndRecordsRealError(t *testing.T) {
	store, err := scheduler.New(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return base }
	// A cron job has Interval == 0: the old removal rule deleted it after
	// this first firing, and the callback reported nil, so the record
	// claimed success for a run that failed.
	job := claimScheduled(t, store, scheduler.Job{
		ID: "daily", Name: "daily", Cron: "0 9 * * *", Timezone: "UTC",
		Prompt: "run", NextRunAt: base,
	}, base)

	runErr := errors.New("provider refused")
	got := runScheduledJob(store, job, func() error { return runErr })
	if !errors.Is(got, runErr) {
		t.Fatalf("runScheduledJob error = %v, want the real run error", got)
	}
	// What RunWithInterval does with the callback result.
	if err := store.FinishAttempt(job.ID, job.AttemptID, got); err != nil {
		t.Fatal(err)
	}
	kept, err := store.Get("daily")
	if err != nil {
		t.Fatalf("cron job was deleted after firing: %v", err)
	}
	if kept.LastStatus != scheduler.StatusError || kept.LastError != "provider refused" {
		t.Fatalf("LastStatus = %q LastError = %q, want error with the real message", kept.LastStatus, kept.LastError)
	}
	if kept.NextRunAt.IsZero() || !kept.NextRunAt.After(base) {
		t.Fatalf("cron job NextRunAt = %v, want a future run", kept.NextRunAt)
	}
}

func TestIntervalJobSurvivesAndRecordsSuccess(t *testing.T) {
	store, err := scheduler.New(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return base }
	job := claimScheduled(t, store, scheduler.Job{
		ID: "hourly", Name: "hourly", Interval: time.Hour, Prompt: "run", NextRunAt: base,
	}, base)
	if got := runScheduledJob(store, job, func() error { return nil }); got != nil {
		t.Fatalf("runScheduledJob error = %v, want nil", got)
	}
	if err := store.FinishAttempt(job.ID, job.AttemptID, nil); err != nil {
		t.Fatal(err)
	}
	kept, err := store.Get("hourly")
	if err != nil {
		t.Fatalf("interval job was deleted after firing: %v", err)
	}
	if kept.LastStatus != scheduler.StatusSuccess {
		t.Fatalf("LastStatus = %q, want success", kept.LastStatus)
	}
}

func TestOneShotJobRemovedAfterFiring(t *testing.T) {
	store, err := scheduler.New(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return base }
	job := claimScheduled(t, store, scheduler.Job{
		ID: "once", Name: "once", RunAt: base, Prompt: "run", NextRunAt: base,
	}, base)
	runErr := errors.New("boom")
	if got := runScheduledJob(store, job, func() error { return runErr }); !errors.Is(got, runErr) {
		t.Fatalf("runScheduledJob error = %v, want the real run error", got)
	}
	if _, err := store.Get("once"); err == nil {
		t.Fatal("one-shot job kept after firing; it can never fire again")
	}
}

func TestIsOneShotJob(t *testing.T) {
	base := time.Date(2026, time.January, 2, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		job  scheduler.Job
		want bool
	}{
		{scheduler.Job{Cron: "0 9 * * *"}, false},
		{scheduler.Job{Interval: time.Hour}, false},
		{scheduler.Job{RunAt: base}, true},
		{scheduler.Job{}, false},
	}
	for _, tc := range cases {
		if got := isOneShotJob(tc.job); got != tc.want {
			t.Errorf("isOneShotJob(%+v) = %v, want %v", tc.job, got, tc.want)
		}
	}
}
