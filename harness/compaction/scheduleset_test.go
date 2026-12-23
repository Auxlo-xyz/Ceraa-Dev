package compaction

import (
	"context"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
)

func scheduleStoreWithJobs(t *testing.T, jobs ...scheduler.Job) string {
	t.Helper()
	path := t.TempDir() + "/scheduler.json"
	store, err := scheduler.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if err := store.Add(job); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestScheduleSetBlock(t *testing.T) {
	c := &Compactor{}
	if got := c.scheduleSetBlock("ses-1"); got != "" {
		t.Fatalf("no scheduler file should give no block, got %q", got)
	}
	c.SchedulerFile = scheduleStoreWithJobs(t,
		scheduler.Job{ID: "job_1", Name: "kept-poll", SessionID: "ses-1", Interval: 30 * time.Minute},
		scheduler.Job{ID: "job_2", Name: "other-chat-poll", SessionID: "ses-2", Interval: 30 * time.Minute},
		scheduler.Job{ID: "job_3", Name: "unowned-poll", Interval: 30 * time.Minute},
	)
	got := c.scheduleSetBlock("ses-1")
	if !strings.Contains(got, "<schedule-set>") || !strings.Contains(got, "Scheduled follow-ups you have set") ||
		!strings.Contains(got, "job_1") || !strings.Contains(got, "kept-poll") {
		t.Fatalf("block = %q", got)
	}
	// Another session's job, and a job with no session, are not this
	// session's schedules to carry across a fold.
	if strings.Contains(got, "job_2") || strings.Contains(got, "other-chat-poll") ||
		strings.Contains(got, "job_3") || strings.Contains(got, "unowned-poll") {
		t.Fatalf("block leaked another session's jobs: %q", got)
	}
	// The snapshot is framed with its as-of time so a reader can tell it
	// may have gone stale since the fold.
	if !strings.Contains(got, "as of ") || !strings.Contains(got, "can go stale") {
		t.Fatalf("block is not framed as a snapshot: %q", got)
	}
	if got := c.scheduleSetBlock("ses-without-jobs"); got != "" {
		t.Fatalf("a session with no jobs should give no block, got %q", got)
	}
	if got := c.scheduleSetBlock(""); got != "" {
		t.Fatalf("no session should give no block, got %q", got)
	}

	c.SchedulerFile = scheduleStoreWithJobs(t)
	if got := c.scheduleSetBlock("ses-1"); got != "" {
		t.Fatalf("no jobs should give no block, got %q", got)
	}
}

func TestScheduleSetStripAndRefresh(t *testing.T) {
	old := "memory body\n\n<schedule-set>\nSchedule(s) you've set:\n- job_old: stale-poll\n</schedule-set>"
	if got := stripScheduleSet(old); strings.Contains(got, "schedule-set") || strings.Contains(got, "stale-poll") {
		t.Fatalf("strip left the snapshot behind: %q", got)
	}
	fresh := "<schedule-set>\nScheduled follow-ups you have set (as of now):\n- fresh-poll (job_new), every 30m0s\n</schedule-set>"
	got := appendScheduleSet(old, fresh)
	if strings.Count(got, "<schedule-set>") != 1 || strings.Contains(got, "stale-poll") ||
		!strings.Contains(got, "fresh-poll") {
		t.Fatalf("append piled snapshots up: %q", got)
	}

	// A rewritten transcript keeps one snapshot, on the newest checkpoint.
	messages := []sessionstore.Message{
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: old}},
		{Role: llm.RoleUser, Content: "keep going"},
		{Role: llm.RoleSystem, Content: "<conversation-checkpoint>", Compaction: &sessionstore.CompactionInfo{Memory: "newer memory\n\n" + fresh}},
	}
	refreshed := refreshScheduleBlocks(messages, fresh)
	blocks := 0
	for _, message := range refreshed {
		if message.Compaction != nil {
			blocks += strings.Count(message.Compaction.Memory, "<schedule-set>")
			if strings.Contains(message.Compaction.Memory, "stale-poll") {
				t.Fatalf("stale snapshot survived the refresh: %q", message.Compaction.Memory)
			}
		}
	}
	if blocks != 1 {
		t.Fatalf("refreshed transcript carries %d snapshots, want 1", blocks)
	}
	if !strings.Contains(refreshed[2].Compaction.Memory, "fresh-poll") {
		t.Fatalf("fresh snapshot is not on the newest checkpoint: %q", refreshed[2].Compaction.Memory)
	}
	// The originals are untouched: the rewrite shares pointers with the
	// session it replaces until it lands.
	if !strings.Contains(messages[0].Compaction.Memory, "stale-poll") {
		t.Fatal("refresh mutated the original checkpoint")
	}
	// No jobs left means no snapshot left.
	cleared := refreshScheduleBlocks(messages, "")
	for _, message := range cleared {
		if message.Compaction != nil && strings.Contains(message.Compaction.Memory, "<schedule-set>") {
			t.Fatalf("snapshot survived with no jobs set: %q", message.Compaction.Memory)
		}
	}
}

// The block used to land only on the chain-merge degradation path, so a
// normal fold dropped the session's schedules from context. This drives
// the normal fold and reads the checkpoint it wrote.
func TestNormalFoldCarriesScheduleSetBlock(t *testing.T) {
	useFazeDocs(t)
	srv := newMemoryServer(t, validTestMemory())
	defer srv.close()
	sess := compactionTestSession()
	live := []llm.Item{{Kind: "text", Role: llm.RoleUser, Text: "fix the index"}}
	c := inBandCompactor(srv.server, live)
	c.MemoryDir = t.TempDir()
	c.SchedulerFile = scheduleStoreWithJobs(t,
		scheduler.Job{ID: "job_1", Name: "kept-poll", SessionID: sess.ID, Interval: 30 * time.Minute},
		scheduler.Job{ID: "job_2", Name: "other-chat-poll", SessionID: "ses-2", Interval: 30 * time.Minute},
	)
	ok, err := c.Compact(context.Background(), sess)
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	if !ok {
		t.Fatal("nothing was compacted")
	}
	found := false
	for _, message := range sess.Messages {
		if message.Compaction == nil {
			continue
		}
		found = true
		memory := message.Compaction.Memory
		if !strings.Contains(memory, "<schedule-set>") || !strings.Contains(memory, "kept-poll") {
			t.Fatalf("normal fold checkpoint carries no schedule block: %q", memory)
		}
		if strings.Contains(memory, "other-chat-poll") {
			t.Fatalf("normal fold checkpoint leaked another session's job: %q", memory)
		}
	}
	if !found {
		t.Fatal("no checkpoint was written to the session")
	}
	// The stored memory is history: the snapshot stays out of it, so the
	// matching index never surfaces a job list frozen at fold time.
	stored, exists, err := ReadMemory(c.MemoryDir, sess.ID)
	if err != nil || !exists || len(stored.Entries) != 1 {
		t.Fatalf("stored memory missing: exists=%v err=%v entries=%d", exists, err, len(stored.Entries))
	}
	if strings.Contains(stored.Entries[0].Memory, "<schedule-set>") {
		t.Fatalf("schedule snapshot was stored in the memory entry: %q", stored.Entries[0].Memory)
	}
}
