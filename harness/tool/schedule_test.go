package tool

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/scheduler"
)

func scheduleSpec(t *testing.T, tool *ScheduleTool, args map[string]any) operation.Spec {
	t.Helper()
	spec, err := tool.Translate(args)
	if err != nil {
		t.Fatalf("Translate(%v): %v", args, err)
	}
	// The coordinator stamps these into every call before the tool runs.
	spec.Args["session_id"] = "sess-1"
	spec.Args["workdir"] = "/tmp/project"
	return spec
}

func TestScheduleCreatesAJobWithTheRunIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduler.json")
	tool := &ScheduleTool{SchedulerFile: path, ChatID: 42}
	spec := scheduleSpec(t, tool, map[string]any{
		"action": "create",
		"name":   "retry the deploy",
		"prompt": "Check whether the deploy went out and retry it if not.",
		"every":  "30m",
	})
	out, err := tool.Run(spec)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out, "next at ") || strings.Contains(out, "0001-01-01") {
		t.Errorf("output does not carry the real fire time: %q", out)
	}

	store, err := scheduler.New(path)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	job := jobs[0]
	if job.SessionID != "sess-1" || job.Project != "/tmp/project" || job.ChatID != 42 {
		t.Errorf("job identity = session %q project %q chat %d, want the run's", job.SessionID, job.Project, job.ChatID)
	}
	if job.Interval != 30*time.Minute {
		t.Errorf("interval = %s, want 30m", job.Interval)
	}
	if job.Name != "retry the deploy" || job.Prompt == "" {
		t.Errorf("job = %+v", job)
	}

	listSpec := scheduleSpec(t, tool, map[string]any{"action": "list"})
	listed, err := tool.Run(listSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listed, job.ID) {
		t.Errorf("list does not show %s: %q", job.ID, listed)
	}

	cancelSpec := scheduleSpec(t, tool, map[string]any{"action": "cancel", "id": job.ID})
	if _, err := tool.Run(cancelSpec); err != nil {
		t.Fatal(err)
	}
	jobs, _ = store.List()
	if len(jobs) != 0 {
		t.Fatalf("job survived cancel: %+v", jobs)
	}
}

func TestScheduleOneShot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduler.json")
	tool := &ScheduleTool{SchedulerFile: path, ChatID: 42}
	at := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	spec := scheduleSpec(t, tool, map[string]any{
		"action": "create",
		"prompt": "Summarise where the goal stands.",
		"at":     at,
	})
	if _, err := tool.Run(spec); err != nil {
		t.Fatalf("Run: %v", err)
	}
	store, _ := scheduler.New(path)
	jobs, _ := store.List()
	if len(jobs) != 1 || jobs[0].Interval != 0 || jobs[0].RunAt.IsZero() {
		t.Fatalf("one-shot job = %+v", jobs)
	}
}

func TestScheduleTranslateRejectsBadShapes(t *testing.T) {
	tool := &ScheduleTool{}
	cases := []map[string]any{
		{"action": "create", "prompt": "x"},
		{"action": "create", "prompt": "x", "every": "30m", "at": time.Now().Add(time.Hour).Format(time.RFC3339)},
		{"action": "create", "every": "30m"},
		{"action": "create", "prompt": "x", "every": "30s"},
		{"action": "create", "prompt": "x", "at": time.Now().Add(-time.Hour).Format(time.RFC3339)},
		{"action": "cancel"},
	}
	for _, args := range cases {
		if _, err := tool.Translate(args); err == nil {
			t.Errorf("Translate(%v) accepted a bad shape", args)
		}
	}
}

func TestScheduleWithoutASchedulerFails(t *testing.T) {
	tool := &ScheduleTool{}
	if _, err := tool.Run(operation.Spec{Type: "schedule", Args: map[string]any{"action": "list"}}); err == nil {
		t.Fatal("a tool with no scheduler file should fail instead of pretending")
	}
}

func TestScheduleCancelAuthorizationAndCreatorStamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduler.json")
	member := &ScheduleTool{SchedulerFile: path, ChatID: -1001, CreatorID: 99, CreatorRole: "member", Scope: "telegram-group:-1001"}
	spec := scheduleSpec(t, member, map[string]any{"action": "create", "prompt": "x", "every": "30m"})
	if _, err := member.Run(spec); err != nil {
		t.Fatal(err)
	}
	store, _ := scheduler.New(path)
	jobs, _ := store.List()
	if len(jobs) != 1 || jobs[0].CreatorID != 99 || jobs[0].CreatorRole != "member" || jobs[0].Scope != "telegram-group:-1001" || jobs[0].ChatID != -1001 {
		t.Fatalf("creator stamp = %+v", jobs)
	}
	other := &ScheduleTool{SchedulerFile: path, ChatID: -1001, CreatorID: 100, CreatorRole: "member", Scope: "telegram-group:-1001"}
	out, err := other.Run(scheduleSpec(t, other, map[string]any{"action": "cancel", "id": jobs[0].ID}))
	if err != nil || !strings.Contains(out, "no follow-up") {
		t.Fatalf("other member cancel = %q err=%v", out, err)
	}
	if jobs, _ = store.List(); len(jobs) != 1 {
		t.Fatal("unauthorized cancel removed job")
	}
	owner := &ScheduleTool{SchedulerFile: path, ChatID: 42, CreatorID: 42, CreatorRole: "owner", Scope: "owner"}
	if _, err := owner.Run(scheduleSpec(t, owner, map[string]any{"action": "cancel", "id": jobs[0].ID})); err != nil {
		t.Fatal(err)
	}
	if jobs, _ = store.List(); len(jobs) != 0 {
		t.Fatal("owner cancel failed")
	}
}
