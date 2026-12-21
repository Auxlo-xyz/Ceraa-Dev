package metrics

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/scheduler"
	"ceraa/internal/auditlog"
	"ceraa/internal/health"
)

var testNow = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

func testService(t *testing.T) *Service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CERAA_AUDIT_FILE", filepath.Join(dir, "audit.jsonl"))
	return &Service{
		Path:          filepath.Join(dir, "metrics.json"),
		OwnerID:       42,
		SchedulerFile: filepath.Join(dir, "scheduler.json"),
		Now:           func() time.Time { return testNow },
	}
}

func goodInput() Input {
	return Input{
		Name: "Revenue", Value: 1250.5, Unit: "USD",
		Period:      Period{Label: "2026-W51"},
		Source:      Source{Kind: SourceFile, Ref: "books/dec.csv"},
		ComputedBy:  "owner spreadsheet",
		Confidence:  ConfidenceHigh,
		ObservedAt:  testNow.Add(-time.Hour),
		MaxAgeHours: 48,
	}
}

func TestSourceIsRequired(t *testing.T) {
	s := testService(t)
	for _, mutate := range []func(*Input){
		func(in *Input) { in.Source = Source{} },
		func(in *Input) { in.Source.Ref = "" },
		func(in *Input) { in.Source.Kind = "guess" },
		func(in *Input) { in.Source = Source{Kind: SourceURL, Ref: "not a url"} },
		func(in *Input) { in.ComputedBy = "" },
		func(in *Input) { in.Unit = "" },
		func(in *Input) { in.Period.Label = "" },
		func(in *Input) { in.Confidence = "certain" },
	} {
		in := goodInput()
		mutate(&in)
		if _, err := s.Add(42, in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Add(%+v) err = %v, want ErrInvalid", in.Source, err)
		}
	}
	rec, err := s.Add(42, goodInput())
	if err != nil {
		t.Fatal(err)
	}
	if rec.ID == "" || rec.Freshness != Fresh || len(rec.Issues) != 0 {
		t.Fatalf("record = %+v", rec)
	}
	if _, err := s.Add(7, goodInput()); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner Add err = %v", err)
	}
	if info, _ := os.Stat(s.Path); info.Mode().Perm() != 0o600 {
		t.Fatalf("metrics file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestFreshnessAndReportCitations(t *testing.T) {
	s := testService(t)
	if _, err := s.Add(42, goodInput()); err != nil {
		t.Fatal(err)
	}
	stale := goodInput()
	stale.Name = "Signups"
	stale.Value = 30
	stale.Unit = "users"
	stale.ObservedAt = testNow.Add(-72 * time.Hour)
	stale.MaxAgeHours = 24
	stale.Source = Source{Kind: SourceTool, Ref: "analytics export 2026-12-15"}
	if _, err := s.Add(42, stale); err != nil {
		t.Fatal(err)
	}
	report, err := s.ReportFor(42, "owner", "Weekly", []string{"Revenue", "Churn"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Revenue: 1250.5 USD (2026-W51)",
		"[source: file:books/dec.csv; computed by owner spreadsheet; confidence high; fresh;",
		"Signups: 30 users",
		"STALE",
		"Churn: no sourced record; add one before reporting a number",
	} {
		if !strings.Contains(report.Text, want) {
			t.Fatalf("report missing %q:\n%s", want, report.Text)
		}
	}
	if len(report.Missing) != 1 || len(report.Stale) != 1 {
		t.Fatalf("missing=%v stale=%v", report.Missing, report.Stale)
	}
	// Every metric line carries a citation.
	for _, line := range strings.Split(report.Text, "\n") {
		if strings.HasPrefix(line, "- ") && strings.Contains(line, ": ") &&
			!strings.Contains(line, "no sourced record") && !strings.Contains(line, "[source:") {
			t.Fatalf("uncited metric line: %q", line)
		}
	}
}

func TestReportFlagsUnsourcedAndScopeIsolation(t *testing.T) {
	records := []Record{
		{ID: "a", Name: "OwnerOnly", Value: 1, Unit: "x", Period: Period{Label: "w"},
			Source: Source{Kind: SourceAudit, Ref: "seq 9"}, ComputedBy: "c",
			Confidence: ConfidenceLow, Scope: "owner", ObservedAt: testNow},
		{ID: "b", Name: "GroupOnly", Value: 2, Unit: "x", Period: Period{Label: "w"},
			Source: Source{Kind: SourceSession, Ref: "s1"}, ComputedBy: "c",
			Confidence: ConfidenceLow, Scope: "telegram-group:-100", ObservedAt: testNow},
		{ID: "c", Name: "Shared", Value: 3, Unit: "x", Period: Period{Label: "w"},
			Source: Source{Kind: SourceURL, Ref: "https://example.com/m"}, ComputedBy: "c",
			Confidence: ConfidenceLow, Scope: "shared", ObservedAt: testNow},
		{ID: "d", Name: "Unsourced", Value: 99, Unit: "x", Period: Period{Label: "w"},
			ComputedBy: "c", Confidence: ConfidenceLow, Scope: "owner", ObservedAt: testNow},
	}
	owner := RenderReport(records, "owner", "", nil, testNow)
	if strings.Contains(owner.Text, "GroupOnly") {
		t.Fatalf("owner report leaked group metric:\n%s", owner.Text)
	}
	if !strings.Contains(owner.Text, "OwnerOnly") || !strings.Contains(owner.Text, "Shared") {
		t.Fatalf("owner report missing visible metrics:\n%s", owner.Text)
	}
	if strings.Contains(owner.Text, "Unsourced: 99") || !strings.Contains(owner.Text, "Flagged records") {
		t.Fatalf("unsourced record not flagged/excluded:\n%s", owner.Text)
	}
	group := RenderReport(records, "telegram-group:-100", "", nil, testNow)
	if strings.Contains(group.Text, "OwnerOnly") || !strings.Contains(group.Text, "GroupOnly") {
		t.Fatalf("group report scope wrong:\n%s", group.Text)
	}
}

func rhythmConfig() RhythmConfig {
	cfg := DefaultRhythm()
	cfg.Enabled = map[string]bool{RhythmMorning: true, RhythmEvening: true}
	cfg.Timezone = "Europe/Berlin"
	return cfg
}

func TestRhythmPreviewApplyIdempotent(t *testing.T) {
	s := testService(t)
	plan, err := s.Preview(42, rhythmConfig())
	if err != nil {
		t.Fatal(err)
	}
	if plan.Applied || len(plan.Jobs) != 2 {
		t.Fatalf("preview = %+v", plan)
	}
	if jobs, _ := scheduler.ListFile(s.SchedulerFile); len(jobs) != 0 {
		t.Fatalf("preview planted jobs: %+v", jobs)
	}
	if _, err := s.Apply(42, rhythmConfig(), false); !errors.Is(err, ErrConfirm) {
		t.Fatalf("unconfirmed apply err = %v", err)
	}
	if _, err := s.Apply(7, rhythmConfig(), true); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("non-owner apply err = %v", err)
	}
	for i := 0; i < 2; i++ {
		applied, err := s.Apply(42, rhythmConfig(), true)
		if err != nil {
			t.Fatal(err)
		}
		if !applied.Applied {
			t.Fatal("apply did not report applied")
		}
	}
	jobs, err := scheduler.ListFile(s.SchedulerFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("re-apply planted duplicates: %+v", jobs)
	}
	for _, job := range jobs {
		if job.Timezone != "Europe/Berlin" || job.ChatID != 42 || job.Scope != "owner" {
			t.Fatalf("job wiring wrong: %+v", job)
		}
	}
	// Turning everything off removes the jobs.
	off := DefaultRhythm()
	if _, err := s.Apply(42, off, true); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := scheduler.ListFile(s.SchedulerFile); len(jobs) != 0 {
		t.Fatalf("off left jobs: %+v", jobs)
	}
}

func TestRhythmValidationQuietAndCap(t *testing.T) {
	s := testService(t)
	bad := rhythmConfig()
	bad.Times[RhythmEvening] = "23:30" // inside 22:00-07:00 quiet
	if _, err := s.Preview(42, bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("quiet-overlap preview err = %v", err)
	}
	bad = rhythmConfig()
	bad.Timezone = "Not/AZone"
	if _, err := s.Preview(42, bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad timezone err = %v", err)
	}
	bad = rhythmConfig()
	bad.DailyCap = 9
	if _, err := s.Preview(42, bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad cap err = %v", err)
	}

	cfg := rhythmConfig()
	cfg.DailyCap = 1
	if _, err := s.Apply(42, cfg, true); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Europe/Berlin")
	morning := time.Date(2026, 12, 18, 8, 0, 0, 0, loc)
	if d := s.ClaimDelivery(RhythmMorning, morning); !d.Allow {
		t.Fatalf("first claim refused: %+v", d)
	}
	if d := s.ClaimDelivery(RhythmMorning, morning.Add(time.Hour)); d.Allow {
		t.Fatal("same kind delivered twice in a day")
	}
	if d := s.ClaimDelivery(RhythmEvening, time.Date(2026, 12, 18, 20, 0, 0, 0, loc)); d.Allow {
		t.Fatal("daily cap of 1 not enforced")
	}
	quiet := time.Date(2026, 12, 19, 23, 0, 0, 0, loc)
	if d := s.Decide(RhythmEvening, quiet); d.Allow || !strings.Contains(d.Reason, "quiet") {
		t.Fatalf("quiet decision = %+v", d)
	}
	if d := s.Decide(RhythmMistake, morning); d.Allow {
		t.Fatal("disabled kind allowed")
	}
}

func TestBuildDraftCitesSources(t *testing.T) {
	rec := Record{ID: "r1", Name: "Revenue", Value: 10, Unit: "USD",
		Period: Period{Label: "2026-W51"}, Source: Source{Kind: SourceFile, Ref: "books.csv"},
		ComputedBy: "sheet", Confidence: ConfidenceHigh, Scope: "owner",
		ObservedAt: testNow.Add(-time.Hour), MaxAgeHours: 48}
	draft := BuildDraft(DraftInputs{
		Kind: RhythmMistake, Now: testNow, Metrics: []Record{rec},
		Audit: []auditlog.Event{
			{Seq: 5, Time: testNow, Type: "run.completed", Outcome: "ok"},
			{Seq: 6, Time: testNow, Type: "tool.failed", Outcome: "error"},
		},
		Health: &health.Report{
			Status: health.StatusDegraded, GeneratedAt: testNow, Version: "1.5.0",
			Counts: health.Counts{Healthy: 3, Degraded: 1},
			Checks: []health.Check{{ID: "disk", Name: "Disk", Status: health.StatusDegraded, Summary: "91% full"}},
		},
		Jobs: []scheduler.Job{
			{ID: "job-1", Name: "Backup", LastStatus: scheduler.StatusError, LastError: "boom"},
		},
	})
	for _, want := range []string{
		"Mistake review draft",
		"[source: file:books.csv;",
		"Audit: 2 event(s), 1 failure(s) [source: audit seq 5-6]",
		"[source: audit seq 6]",
		"[source: health report generated",
		"[source: health check disk]",
		"[source: scheduler job job-1]",
		"Suggested improvements:",
		"Draft only. Nothing was sent anywhere else",
	} {
		if !strings.Contains(draft, want) {
			t.Fatalf("draft missing %q:\n%s", want, draft)
		}
	}
}

func TestBuildDraftFollowThroughBlockPerKind(t *testing.T) {
	lines := []string{"Decisions pending:", "- Ship it: retry or hold?"}
	headings := map[string]string{
		RhythmMorning: "Follow-through for today:",
		RhythmEvening: "Follow-through today:",
		RhythmMistake: "Follow-through mistakes:",
	}
	for kind, heading := range headings {
		draft := BuildDraft(DraftInputs{Kind: kind, Now: testNow, FollowThrough: lines})
		if !strings.Contains(draft, heading+"\nDecisions pending:\n- Ship it: retry or hold?") {
			t.Fatalf("%s draft missing follow-through block:\n%s", kind, draft)
		}
	}
	// Empty lines render nothing: no heading over an empty block.
	draft := BuildDraft(DraftInputs{Kind: RhythmMorning, Now: testNow})
	if strings.Contains(draft, "Follow-through") {
		t.Fatalf("empty follow-through rendered a block:\n%s", draft)
	}
}
