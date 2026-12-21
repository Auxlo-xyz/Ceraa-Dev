package scheduler

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// FuzzSchedulerClaimCompleteRecover drives one job through claim, fenced
// and unfenced completion, recovery, removal and clock advances against a
// model. Invariants: a claim succeeds only when due and not already
// running, run count never goes backwards within one job generation, a
// running job's attempt id names its run count, a wrong-attempt completion
// is refused and changes nothing, and recovery only moves running jobs.
func FuzzSchedulerClaimCompleteRecover(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{7, 7, 7, 1, 1, 2, 3, 5})
	f.Add([]byte{255, 0, 128, 64, 32, 16, 8})
	f.Fuzz(func(t *testing.T, ops []byte) {
		dir, err := os.MkdirTemp("", "scheduler-fuzz-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		base := time.Unix(1700000000, 0).UTC()
		now := base
		store, err := New(filepath.Join(dir, "jobs.json"))
		if err != nil {
			t.Fatal(err)
		}
		store.Now = func() time.Time { return now }

		const id = "fuzz-job"
		add := func() {
			err := store.Add(Job{
				ID: id, Prompt: "p", Interval: time.Minute,
				NextRunAt: now, CreatedAt: now, UpdatedAt: now,
			})
			if err != nil {
				t.Fatalf("Add: %v", err)
			}
		}
		add()
		exists := true
		status := StatusIdle
		runCount := 0
		attempt := ""
		nextRun := now

		check := func(step int) {
			if !exists {
				if _, err := store.Get(id); err == nil {
					t.Fatalf("step %d: removed job still readable", step)
				}
				return
			}
			job, err := store.Get(id)
			if err != nil {
				t.Fatalf("step %d: Get: %v", step, err)
			}
			switch job.LastStatus {
			case StatusIdle, StatusRunning, StatusSuccess, StatusError:
			default:
				t.Fatalf("step %d: status %q outside the vocabulary", step, job.LastStatus)
			}
			if job.LastStatus != status {
				t.Fatalf("step %d: status = %q, model %q", step, job.LastStatus, status)
			}
			if job.RunCount != runCount {
				t.Fatalf("step %d: run count = %d, model %d", step, job.RunCount, runCount)
			}
			if job.AttemptID != attempt {
				t.Fatalf("step %d: attempt = %q, model %q", step, job.AttemptID, attempt)
			}
			if status == StatusRunning && attempt != fmt.Sprintf("%s:%d", id, runCount) {
				t.Fatalf("step %d: running attempt %q does not name run %d", step, attempt, runCount)
			}
		}

		for step, b := range ops {
			switch b % 8 {
			case 0: // claim
				if !exists {
					break
				}
				due := !nextRun.After(now)
				claimed, ok, err := store.Claim(id, now)
				if err != nil {
					t.Fatalf("step %d: Claim: %v", step, err)
				}
				wantOK := due && status != StatusRunning
				if ok != wantOK {
					t.Fatalf("step %d: Claim ok=%v, want %v (due=%v status=%q)", step, ok, wantOK, due, status)
				}
				if ok {
					runCount++
					status = StatusRunning
					attempt = fmt.Sprintf("%s:%d", id, runCount)
					if claimed.AttemptID != attempt || claimed.RunCount != runCount {
						t.Fatalf("step %d: claimed attempt %q count %d, want %q/%d", step, claimed.AttemptID, claimed.RunCount, attempt, runCount)
					}
					nextRun = claimed.NextRunAt
					if !nextRun.After(now) {
						t.Fatalf("step %d: claimed job next run %v not after %v", step, nextRun, now)
					}
				}
			case 1: // fenced completion with the current attempt
				if !exists || attempt == "" {
					break
				}
				want := StatusSuccess
				if b&8 != 0 {
					want = StatusError
				}
				if err := store.CompleteAttempt(id, attempt, want, ""); err != nil {
					t.Fatalf("step %d: CompleteAttempt(current): %v", step, err)
				}
				status = want
			case 2: // fenced completion with a wrong attempt: refused, no change
				if !exists {
					break
				}
				before, _ := store.Get(id)
				if err := store.CompleteAttempt(id, attempt+"-stale", StatusSuccess, ""); err == nil {
					t.Fatalf("step %d: stale attempt completion accepted", step)
				}
				after, _ := store.Get(id)
				if after.LastStatus != before.LastStatus || after.RunCount != before.RunCount || after.AttemptID != before.AttemptID {
					t.Fatalf("step %d: stale completion changed the job: %+v -> %+v", step, before, after)
				}
			case 3: // recovery
				if err := store.Recover(now); err != nil {
					t.Fatalf("step %d: Recover: %v", step, err)
				}
				if exists && status == StatusRunning {
					status = StatusError
				}
			case 4: // advance the clock past the next run
				now = now.Add(2 * time.Minute)
			case 5: // remove, then re-add as a fresh generation
				if exists {
					removed, err := store.Remove(id)
					if err != nil || !removed {
						t.Fatalf("step %d: Remove = %v, %v", step, removed, err)
					}
					exists = false
				} else {
					add()
					exists = true
					status = StatusIdle
					runCount = 0
					attempt = ""
					nextRun = now
				}
			case 6: // unfenced completion (legacy path, current contract)
				if !exists {
					break
				}
				want := StatusSuccess
				if b&8 != 0 {
					want = StatusError
				}
				if err := store.Complete(id, want, ""); err != nil {
					t.Fatalf("step %d: Complete: %v", step, err)
				}
				status = want
			case 7: // invalid completion status is refused
				if !exists {
					break
				}
				if err := store.Complete(id, StatusRunning, ""); err == nil {
					t.Fatalf("step %d: completion to running accepted", step)
				}
			}
			check(step)
		}
	})
}
