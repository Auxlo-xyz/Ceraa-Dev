package telegram

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"ceraa/harness/scheduler"
	"ceraa/harness/tool"
	"ceraa/internal/config"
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

func TestValidateScheduledJobCreatorScope(t *testing.T) {
	groupTestState(t)
	_ = defaultState.mutateGroup(testGroupID, "Builders", func(g *groupConfig) {
		g.Approved, g.Present = true, true
	})
	store, err := scheduler.New(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	member := scheduler.Job{ID: "member", ChatID: testGroupID, CreatorID: 99, CreatorRole: "member", Scope: telegramPrivacyScope(testGroupID), Interval: time.Hour, Prompt: "x"}
	if err := store.Add(member); err != nil {
		t.Fatal(err)
	}
	actor, err := validateScheduledJob(store, member)
	if err != nil || actor.userID != 99 || !actor.restricted {
		t.Fatalf("member job actor = %+v err=%v, want restricted creator", actor, err)
	}
	// Planted scope flip: group job claiming owner scope is stopped and removed.
	planted := scheduler.Job{ID: "planted", ChatID: testGroupID, CreatorID: 99, CreatorRole: "member", Scope: "owner", Interval: time.Hour, Prompt: "x"}
	if err := store.Add(planted); err != nil {
		t.Fatal(err)
	}
	if _, err := validateScheduledJob(store, planted); err == nil {
		t.Fatal("scope-flipped planted job validated")
	}
	if _, err := store.Get("planted"); err == nil {
		t.Fatal("planted job not stopped")
	}
	// Disable stops member jobs at fire time.
	_ = defaultState.mutateGroup(testGroupID, "", func(g *groupConfig) { g.Disabled = true })
	if _, err := validateScheduledJob(store, member); err == nil {
		t.Fatal("member job validated in disabled group")
	}
	if _, err := store.Get("member"); err == nil {
		t.Fatal("member job survived group disable")
	}
	// Owner group job pauses, not deleted, while disabled.
	ownerJob := scheduler.Job{ID: "owner-group", ChatID: testGroupID, CreatorID: testOwnerID, CreatorRole: "owner", Scope: telegramPrivacyScope(testGroupID), Interval: time.Hour, Prompt: "x"}
	if err := store.Add(ownerJob); err != nil {
		t.Fatal(err)
	}
	if _, err := validateScheduledJob(store, ownerJob); err == nil {
		t.Fatal("owner group job fired while disabled")
	}
	if _, err := store.Get("owner-group"); err != nil {
		t.Fatal("owner group job deleted instead of paused")
	}
	// Legacy job reads as owner in owner DM.
	legacy := scheduler.Job{ID: "legacy", ChatID: testOwnerID, Interval: time.Hour, Prompt: "x"}
	actor, err = validateScheduledJob(store, legacy)
	if err != nil || actor.userID != testOwnerID || actor.restricted {
		t.Fatalf("legacy actor = %+v err=%v", actor, err)
	}
}

func TestRegistryBindsScheduleAndMediaToRunChat(t *testing.T) {
	groupTestState(t)
	cfg := &config.Config{SchedulerFile: filepath.Join(t.TempDir(), "scheduler.json")}
	cfg.Telegram.AllowedUserID = testOwnerID
	cfg.Telegram.BotToken = "test-token"
	registry := telegramRegistryForActor(cfg, "u", testGroupID, runActor{userID: testOwnerID})
	sched, ok := registry.Get("schedule")
	if !ok {
		t.Fatal("schedule missing")
	}
	st, ok := sched.(*tool.ScheduleTool)
	if !ok || st.ChatID != testGroupID || st.CreatorID != testOwnerID || st.CreatorRole != "owner" || st.Scope != telegramPrivacyScope(testGroupID) {
		t.Fatalf("schedule binding = %+v", st)
	}
	media, ok := registry.Get("send_media")
	if !ok {
		t.Fatal("send_media missing")
	}
	smt, ok := media.(*tool.SendMediaTool)
	if !ok {
		t.Fatalf("send_media type %T", media)
	}
	sender, ok := smt.Sender.(*telegramMediaSender)
	if !ok || sender.chatID != testGroupID {
		t.Fatalf("send_media destination = %+v, want group %d not owner DM", sender, testGroupID)
	}
}
