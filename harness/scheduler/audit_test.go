package scheduler

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/internal/auditlog"
)

func TestScheduleChangesAreAudited(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CERAA_AUDIT_FILE", auditPath)
	store, err := New(filepath.Join(t.TempDir(), "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.January, 2, 3, 4, 0, 0, time.UTC)
	store.Now = func() time.Time { return base }
	job := Job{ID: "daily", Cron: "0 9 * * *", Timezone: "UTC",
		Prompt: "report with api_key=sk-ant-1234567890abcdefghij",
		ChatID: -100, CreatorID: 7, CreatorRole: "member", Scope: "telegram-group:-100"}
	if err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remove("daily"); err != nil {
		t.Fatal(err)
	}
	events, err := auditlog.Read(auditlog.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Type != "schedule.created" || events[1].Type != "schedule.deleted" {
		t.Fatalf("schedule events = %+v", events)
	}
	if events[0].Actor.ID != "7" || events[0].Actor.Role != "member" || events[0].Detail["cron"] != "0 9 * * *" {
		t.Fatalf("schedule attribution = %+v", events[0])
	}
	if strings.Contains(events[0].Summary, "sk-ant-") {
		t.Fatalf("schedule prompt leaked a credential: %q", events[0].Summary)
	}
}
