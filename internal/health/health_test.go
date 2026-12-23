package health

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/scheduler"
	"ceraa/internal/auditlog"
	"ceraa/internal/backup"
	"ceraa/internal/config"
	"ceraa/internal/provision"
)

var testNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func boolPtr(v bool) *bool { return &v }

// healthyCollector is a fully green fixture: every host reading is
// injected, so the verdict never depends on the machine running the test.
func healthyCollector(t *testing.T) *Collector {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	desired := false
	provider := &ProviderInput{ID: "default", Model: "m1", Configured: true}
	return &Collector{
		Settings: ResolveSettings(config.HealthConfig{}),
		Config:   &config.Config{SchedulerFile: filepath.Join(dir, "scheduler.json")},
		Now:      func() time.Time { return testNow },
		Runtime: Runtime{
			Provider:  provider,
			Poll:      PollInput{Known: true, Running: true, LastSuccessAt: testNow.Add(-10 * time.Second)},
			Tunnel:    &TunnelInput{Enabled: true, Desired: &desired, Service: "stopped", BinaryPresent: true},
			Scheduler: SchedulerInput{Known: true, Running: true},
			Update:    UpdateInput{Checked: true, Latest: "1.4.3"},
			Sessions:  func() (int, error) { return 4, nil },
		},
		DiskStat:   func(string) (uint64, uint64, bool) { return 100 << 30, 60 << 30, true },
		MemoryStat: func() (uint64, uint64, bool) { return 8 << 30, 4 << 30, true },
		Audit: func(time.Time) (auditlog.Snapshot, error) {
			return auditlog.Snapshot{Count: 12, Head: "abcdef0123456789", RecentRuns: 5}, nil
		},
		Backups: func(string) ([]backup.Listed, error) {
			return []backup.Listed{{
				Name:   "ceraa-backup-test.ceraabak",
				Header: &backup.Header{CreatedAt: testNow.Add(-2 * time.Hour)},
			}}, nil
		},
		Jobs: func(string) ([]scheduler.Job, error) {
			return []scheduler.Job{{ID: "daily", NextRunAt: testNow.Add(time.Hour), LastStatus: scheduler.StatusSuccess}}, nil
		},
		Companions: func() []provision.CompanionStatus {
			return []provision.CompanionStatus{
				{Name: "ocellus", OK: true},
				{Name: "anomis", OK: true},
				{Name: "faze-cdylib", OK: true, Library: true},
			}
		},
		Writable: func(string) error { return nil },
		Claims:   func() (int, error) { return 7, nil },
	}
}

func checkByID(t *testing.T, report Report, id string) Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.ID == id {
			return check
		}
	}
	t.Fatalf("no %q check in %+v", id, report.Checks)
	return Check{}
}

func TestCollectHealthyFixture(t *testing.T) {
	report := healthyCollector(t).Collect(context.Background())
	if report.Status != StatusHealthy {
		t.Fatalf("status = %s, problems = %+v", report.Status, report.Problems())
	}
	if report.Status.ExitCode() != 0 {
		t.Errorf("exit code = %d, want 0", report.Status.ExitCode())
	}
	want := []string{"provider", "bot_polling", "tunnel", "disk", "memory", "store",
		"scheduler", "companions", "audit_chain", "backup", "version", "recent_runs"}
	if len(report.Checks) != len(want) {
		t.Fatalf("checks = %d, want %d", len(report.Checks), len(want))
	}
	for i, id := range want {
		if report.Checks[i].ID != id {
			t.Errorf("check %d = %q, want %q", i, report.Checks[i].ID, id)
		}
	}
}

func TestCollectDegradedAndUnhealthyRollUp(t *testing.T) {
	// First boot setup state is guidance, not degradation: no backup
	// yet and an unconfigured provider read as info, the report stays
	// healthy, nothing fingerprints, and no alert fires. The guidance
	// itself stays in the report for ceraa health and the Mini App.
	c := healthyCollector(t)
	c.Runtime.Provider.Configured = false
	c.Backups = func(string) ([]backup.Listed, error) { return nil, nil }
	report := c.Collect(context.Background())
	if report.Status != StatusHealthy || report.Status.ExitCode() != 0 {
		t.Fatalf("first boot status = %s exit %d, want healthy/0 (%+v)", report.Status, report.Status.ExitCode(), report.Problems())
	}
	if got := checkByID(t, report, "backup"); got.Status != StatusInfo || got.Detail != "make one with ceraa backup create" {
		t.Errorf("backup = %s %q, want info with create guidance", got.Status, got.Detail)
	}
	if got := checkByID(t, report, "provider"); got.Status != StatusInfo {
		t.Errorf("provider = %s, want info when unconfigured", got.Status)
	}
	if len(report.Problems()) != 0 || report.Fingerprint() != "" || report.Counts.Info != 2 {
		t.Errorf("problems=%+v fingerprint=%q info=%d, want none/empty/2", report.Problems(), report.Fingerprint(), report.Counts.Info)
	}
	if _, alert := EvaluateAlert(AlertState{}, report, testNow, time.Hour, true); alert != nil {
		t.Fatalf("first boot alerted: %+v", alert)
	}

	// Damaged backups are a fault, not setup state.
	c = healthyCollector(t)
	c.Backups = func(string) ([]backup.Listed, error) {
		return []backup.Listed{{Name: "broken.ceraabak", Error: "bad header"}}, nil
	}
	report = c.Collect(context.Background())
	if got := checkByID(t, report, "backup"); got.Status != StatusDegraded || report.Status != StatusDegraded {
		t.Errorf("damaged backup = %s report %s, want degraded/degraded", got.Status, report.Status)
	}

	// A real fault still rolls up degraded.
	c = healthyCollector(t)
	c.DiskStat = func(string) (uint64, uint64, bool) { return 100, 5, true }
	report = c.Collect(context.Background())
	if report.Status != StatusDegraded || report.Status.ExitCode() != 1 {
		t.Fatalf("status = %s exit %d, want degraded/1 (%+v)", report.Status, report.Status.ExitCode(), report.Problems())
	}

	c = healthyCollector(t)
	c.Audit = func(time.Time) (auditlog.Snapshot, error) {
		return auditlog.Snapshot{Count: 3}, errors.New("audit chain broken at seq 3")
	}
	report = c.Collect(context.Background())
	if report.Status != StatusUnhealthy || report.Status.ExitCode() != 2 {
		t.Fatalf("status = %s exit %d, want unhealthy/2", report.Status, report.Status.ExitCode())
	}
	if got := checkByID(t, report, "recent_runs"); got.Status != StatusUnknown {
		t.Errorf("recent_runs = %s, want unknown behind a broken chain", got.Status)
	}
}

func TestThresholdChecks(t *testing.T) {
	c := healthyCollector(t)
	c.DiskStat = func(string) (uint64, uint64, bool) { return 100, 5, true } // 95% used
	c.MemoryStat = func() (uint64, uint64, bool) { return 100, 1, true }     // 99% used
	c.Runtime.Poll.LastSuccessAt = testNow.Add(-10 * time.Minute)
	c.Jobs = func(string) ([]scheduler.Job, error) {
		return []scheduler.Job{{ID: "late", NextRunAt: testNow.Add(-time.Hour), LastStatus: scheduler.StatusIdle}}, nil
	}
	c.Audit = func(time.Time) (auditlog.Snapshot, error) {
		return auditlog.Snapshot{Count: 1, RecentRuns: 20, RecentRunFailures: 4, LastRunFailureAt: testNow}, nil
	}
	c.Backups = func(string) ([]backup.Listed, error) {
		return []backup.Listed{{Name: "old", Header: &backup.Header{CreatedAt: testNow.Add(-10 * 24 * time.Hour)}}}, nil
	}
	report := c.Collect(context.Background())
	for id, want := range map[string]Status{
		"disk": StatusDegraded, "memory": StatusUnhealthy, "bot_polling": StatusUnhealthy,
		"scheduler": StatusDegraded, "recent_runs": StatusDegraded, "backup": StatusDegraded,
	} {
		if got := checkByID(t, report, id); got.Status != want {
			t.Errorf("%s = %s (%s), want %s", id, got.Status, got.Summary, want)
		}
	}
}

func TestProviderProbeIsOptionalAndFree(t *testing.T) {
	c := healthyCollector(t)
	probed := false
	c.Runtime.Provider.Probe = func(context.Context) (Status, string) {
		probed = true
		return StatusDegraded, "cannot reach provider: dial timeout"
	}
	report := c.Collect(context.Background())
	if probed {
		t.Fatal("probe ran while disabled; health must not call the provider unasked")
	}
	if got := checkByID(t, report, "provider"); got.Status != StatusHealthy {
		t.Fatalf("provider = %s, want healthy on configured state alone", got.Status)
	}

	c.Settings.ProviderProbe = true
	report = c.Collect(context.Background())
	if !probed {
		t.Fatal("probe did not run when enabled")
	}
	if got := checkByID(t, report, "provider"); got.Status != StatusDegraded {
		t.Errorf("provider = %s, want degraded when the probe fails", got.Status)
	}
}

func TestTunnelDesiredState(t *testing.T) {
	c := healthyCollector(t)
	desired := true
	c.Runtime.Tunnel = &TunnelInput{Enabled: true, Desired: &desired, Service: "stopped", BinaryPresent: true}
	if got := checkByID(t, c.Collect(context.Background()), "tunnel"); got.Status != StatusDegraded {
		t.Errorf("desired-but-down tunnel = %s, want degraded", got.Status)
	}
	desired = false
	if got := checkByID(t, c.Collect(context.Background()), "tunnel"); got.Status != StatusHealthy {
		t.Errorf("sleeping tunnel = %s, want healthy (on-demand sleep is the design)", got.Status)
	}
	c.Runtime.Tunnel = &TunnelInput{Enabled: false, DisabledReason: "CERAA_MINIAPP_TUNNEL=0"}
	if got := checkByID(t, c.Collect(context.Background()), "tunnel"); got.Status != StatusHealthy {
		t.Errorf("disabled tunnel = %s, want healthy", got.Status)
	}
}

func TestResolveSettingsDefaultsAndClamps(t *testing.T) {
	s := ResolveSettings(config.HealthConfig{})
	if !s.Enabled || !s.AlertsEnabled || s.ProviderProbe {
		t.Errorf("defaults = %+v, want enabled+alerts, probe off", s)
	}
	if s.Interval != 5*time.Minute || s.Cooldown != time.Hour {
		t.Errorf("interval/cooldown = %s/%s", s.Interval, s.Cooldown)
	}
	s = ResolveSettings(config.HealthConfig{
		Enabled: boolPtr(false), ProviderProbe: boolPtr(true),
		IntervalSeconds: 1, DiskWarnPercent: 95, DiskCriticalPercent: 90,
	})
	if s.Enabled || !s.ProviderProbe {
		t.Errorf("toggles = %+v", s)
	}
	if s.Interval != 30*time.Second {
		t.Errorf("interval floor = %s, want 30s", s.Interval)
	}
	if s.DiskCriticalPercent < s.DiskWarnPercent {
		t.Errorf("critical %v below warn %v", s.DiskCriticalPercent, s.DiskWarnPercent)
	}
}

func reportWith(status Status, problems ...string) Report {
	report := Report{Status: status}
	for _, id := range problems {
		report.Checks = append(report.Checks, Check{ID: id, Name: id, Status: status, Summary: id + " problem"})
	}
	report.Checks = append(report.Checks, Check{ID: "version", Name: "Version", Status: StatusHealthy})
	return report
}

func TestAlertTransitionsCooldownAndDedupe(t *testing.T) {
	cooldown := time.Hour
	now := testNow

	// Healthy first: silent.
	state, alert := EvaluateAlert(AlertState{}, reportWith(StatusHealthy), now, cooldown, true)
	if alert != nil {
		t.Fatalf("healthy alerted: %+v", alert)
	}
	// Entering degraded alerts once.
	state, alert = EvaluateAlert(state, reportWith(StatusDegraded, "disk"), now, cooldown, true)
	if alert == nil || alert.Kind != "degraded" {
		t.Fatalf("entry alert = %+v", alert)
	}
	state = MarkAlertRecorded(state, alert, now)
	// Same problem again: deduped.
	state, alert = EvaluateAlert(state, reportWith(StatusDegraded, "disk"), now.Add(10*time.Minute), cooldown, true)
	if alert != nil {
		t.Fatalf("same fingerprint re-alerted: %+v", alert)
	}
	// A different problem inside the cooldown pends instead of logging.
	state, alert = EvaluateAlert(state, reportWith(StatusDegraded, "backup"), now.Add(20*time.Minute), cooldown, true)
	if alert != nil || !state.Pending {
		t.Fatalf("cooldown change alert=%+v pending=%v, want pended", alert, state.Pending)
	}
	// After the cooldown the pended alert logs.
	state, alert = EvaluateAlert(state, reportWith(StatusDegraded, "backup"), now.Add(2*time.Hour), cooldown, true)
	if alert == nil {
		t.Fatal("pended alert never logged after cooldown")
	}
	state = MarkAlertRecorded(state, alert, now.Add(2*time.Hour))
	// Worsening bypasses the cooldown.
	state, alert = EvaluateAlert(state, reportWith(StatusUnhealthy, "audit_chain"), now.Add(2*time.Hour+time.Minute), cooldown, true)
	if alert == nil || alert.Kind != "unhealthy" {
		t.Fatalf("worsening alert = %+v", alert)
	}
	state = MarkAlertRecorded(state, alert, now.Add(2*time.Hour+time.Minute))
	// Improving to degraded is silent; recovery closes the incident,
	// pended by the cooldown, then logged.
	state, alert = EvaluateAlert(state, reportWith(StatusDegraded, "disk"), now.Add(2*time.Hour+2*time.Minute), cooldown, true)
	if alert != nil {
		t.Fatalf("improvement alerted: %+v", alert)
	}
	state, alert = EvaluateAlert(state, reportWith(StatusHealthy), now.Add(2*time.Hour+3*time.Minute), cooldown, true)
	if alert != nil || !state.Pending {
		t.Fatalf("recovery inside cooldown alert=%+v pending=%v, want pended", alert, state.Pending)
	}
	state, alert = EvaluateAlert(state, reportWith(StatusHealthy), now.Add(4*time.Hour), cooldown, true)
	if alert == nil || alert.Kind != "recovered" {
		t.Fatalf("pended recovery = %+v", alert)
	}
	state = MarkAlertRecorded(state, alert, now.Add(4*time.Hour))
	if state.AlertedFingerprint != "" || state.Pending {
		t.Errorf("state after recovery = %+v", state)
	}
}

func TestAlertSilentProblemRecoversSilently(t *testing.T) {
	now := testNow
	// Alerts off while the problem stands, then on: no replay.
	state, alert := EvaluateAlert(AlertState{}, reportWith(StatusDegraded, "disk"), now, time.Hour, false)
	if alert != nil {
		t.Fatalf("alerts-off alerted: %+v", alert)
	}
	state, alert = EvaluateAlert(state, reportWith(StatusDegraded, "disk"), now.Add(time.Hour), time.Hour, true)
	if alert != nil {
		t.Fatalf("re-enabling replayed a standing problem: %+v", alert)
	}
	state, alert = EvaluateAlert(state, reportWith(StatusHealthy), now.Add(2*time.Hour), time.Hour, true)
	if alert != nil {
		t.Fatalf("recovery announced for a problem never announced: %+v", alert)
	}
	_ = state
}

func TestAlertStatePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health-state.json")
	want := AlertState{
		LastStatus: StatusDegraded, LastFingerprint: "disk=degraded",
		AlertedFingerprint: "disk=degraded", LastAlertAt: testNow, Pending: true,
	}
	if err := SaveAlertState(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state mode = %o, want 600", info.Mode().Perm())
	}
	got := LoadAlertState(path)
	if got.LastStatus != want.LastStatus || got.AlertedFingerprint != want.AlertedFingerprint || !got.Pending {
		t.Errorf("loaded = %+v, want %+v", got, want)
	}
	if got := LoadAlertState(filepath.Join(t.TempDir(), "missing.json")); got.LastStatus != "" {
		t.Errorf("missing state = %+v, want fresh", got)
	}
}

// TestAlertLogTextIsNotChatCopy pins the surface split: a degraded
// transition renders as one plain daemon-log line, with none of the
// emoji, bullet block, or owner instruction the old chat DM carried.
func TestAlertLogTextIsNotChatCopy(t *testing.T) {
	report := Report{Status: StatusDegraded, Checks: []Check{{
		ID: "tunnel", Name: "Mini App tunnel", Status: StatusDegraded,
		Summary: "tunnel should be up but is error",
	}}}
	_, alert := EvaluateAlert(AlertState{}, report, testNow, time.Hour, true)
	if alert == nil {
		t.Fatal("degraded transition produced no alert")
	}
	want := "health monitor: degraded; Mini App tunnel: tunnel should be up but is error"
	if alert.LogText != want {
		t.Errorf("LogText = %q, want %q", alert.LogText, want)
	}
	for _, chatOnly := range []string{"\n", "•", "🟠", "Run `ceraa health`"} {
		if strings.Contains(alert.LogText, chatOnly) {
			t.Errorf("LogText carries chat copy %q: %q", chatOnly, alert.LogText)
		}
	}
}
