package compaction

import (
	"strings"
	"testing"
	"time"

	"ceraa/harness/scheduler"
)

func TestScheduleSetBlock(t *testing.T) {
	c := &Compactor{}
	if got := c.scheduleSetBlock(); got != "" {
		t.Fatalf("no scheduler file should give no block, got %q", got)
	}
	path := t.TempDir() + "/scheduler.json"
	store, err := scheduler.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Add(scheduler.Job{ID: "job_1", Name: "kept-poll", Interval: 30 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	c.SchedulerFile = path
	got := c.scheduleSetBlock()
	if !strings.Contains(got, "<schedule-set>") || !strings.Contains(got, "Schedule(s) you've set:") ||
		!strings.Contains(got, "job_1") || !strings.Contains(got, "kept-poll") {
		t.Fatalf("block = %q", got)
	}

	empty := t.TempDir() + "/scheduler.json"
	if _, err := scheduler.NewStore(empty); err != nil {
		t.Fatal(err)
	}
	c.SchedulerFile = empty
	if got := c.scheduleSetBlock(); got != "" {
		t.Fatalf("no jobs should give no block, got %q", got)
	}
}
