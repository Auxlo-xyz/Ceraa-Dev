// Package health is Ceraa's local health model: one report that answers
// "is this install well" for the CLI, doctor, the Mini App, and the
// daemon log monitor, from the same checks so the surfaces cannot
// disagree. Health transitions are logged, never sent to Telegram chat.
//
// Everything here is local. No telemetry leaves the machine: the only
// network call a collection can make is the optional provider reachability
// probe, and that is off unless the operator turns it on (it is a GET on
// the provider's models route, never a billed completion). The update
// check likewise reports the daemon's cached answer; a health poll never
// probes a release endpoint on its own.
package health

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/scheduler"
	"ceraa/internal/auditlog"
	"ceraa/internal/backup"
	"ceraa/internal/build"
	"ceraa/internal/config"
	"ceraa/internal/envs"
	"ceraa/internal/paths"
	"ceraa/internal/provision"
	"ceraa/internal/secret"
)

// Status is one check's verdict, and the report's roll-up of them.
type Status string

const (
	StatusHealthy   Status = "healthy"
	StatusDegraded  Status = "degraded"
	StatusUnhealthy Status = "unhealthy"
	StatusUnknown   Status = "unknown"
	// StatusInfo is setup-state guidance, not a fault: no backup yet,
	// provider not configured, a companion not provisioned. It shows in
	// the report and Mini App so the next step is visible, but it never
	// rolls the report up, never fingerprints, and never alerts. A
	// first boot is not degraded for being new.
	StatusInfo Status = "info"
)

// severity orders statuses for the roll-up. Unknown sits with degraded:
// a check that could not answer is not evidence of health, but it is not
// a proven fault either.
func (s Status) severity() int {
	switch s {
	case StatusUnhealthy:
		return 3
	case StatusDegraded, StatusUnknown:
		return 2
	case StatusHealthy:
		return 1
	case StatusInfo:
		return 0
	default:
		return 2
	}
}

// ExitCode maps a report status to the CLI exit code: 0 healthy,
// 1 degraded, 2 unhealthy, 3 unknown. The Nagios shape, so a supervisor
// or cron wrapper can branch on it without parsing JSON.
func (s Status) ExitCode() int {
	switch s {
	case StatusHealthy:
		return 0
	case StatusDegraded:
		return 1
	case StatusUnhealthy:
		return 2
	default:
		return 3
	}
}

// Check is one named verdict. Summary is the one line a human reads;
// Detail carries the evidence behind it; Metrics carries the numbers a
// script or the dashboard formats for itself. No secret values, tokens,
// or prompt text ever land in any of the three.
type Check struct {
	ID      string         `json:"id"`
	Name    string         `json:"name"`
	Status  Status         `json:"status"`
	Summary string         `json:"summary"`
	Detail  string         `json:"detail,omitempty"`
	Metrics map[string]any `json:"metrics,omitempty"`
}

// Report is one collection: the roll-up, when it was taken, the build
// that took it, and every check in a stable order.
type Report struct {
	Status      Status    `json:"status"`
	GeneratedAt time.Time `json:"generated_at"`
	Version     string    `json:"version"`
	Checks      []Check   `json:"checks"`
	Counts      Counts    `json:"counts"`
}

// Counts tallies checks by status for the one-line surfaces.
type Counts struct {
	Healthy   int `json:"healthy"`
	Degraded  int `json:"degraded"`
	Unhealthy int `json:"unhealthy"`
	Unknown   int `json:"unknown"`
	Info      int `json:"info"`
}

// Problems returns the fault checks, worst first. Info checks are
// guidance, not problems, and never appear here or in alert text.
func (r Report) Problems() []Check {
	var out []Check
	for _, check := range r.Checks {
		if check.Status != StatusHealthy && check.Status != StatusInfo {
			out = append(out, check)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Status.severity() > out[j].Status.severity()
	})
	return out
}

// Fingerprint identifies the problem set: which checks are in which
// non-healthy state. Details and metrics are excluded on purpose, so a
// disk creeping from 91% to 92% is the same incident, not a new alert.
func (r Report) Fingerprint() string {
	parts := make([]string, 0, len(r.Checks))
	for _, check := range r.Checks {
		if check.Status != StatusHealthy && check.Status != StatusInfo {
			parts = append(parts, check.ID+"="+string(check.Status))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// Settings is the resolved health policy: config file and environment
// already merged, defaults applied, values clamped to sane ranges.
type Settings struct {
	Enabled                 bool
	AlertsEnabled           bool
	ProviderProbe           bool
	Interval                time.Duration
	Cooldown                time.Duration
	DiskWarnPercent         float64
	DiskCriticalPercent     float64
	MemoryWarnPercent       float64
	MemoryCriticalPercent   float64
	BackupWarnAge           time.Duration
	BackupCriticalAge       time.Duration
	RunFailureWindow        time.Duration
	RunFailureWarnCount     int
	RunFailureCriticalCount int
	PollStale               time.Duration
	SchedulerOverdue        time.Duration
}

// ResolveSettings merges a config health section over the compiled
// defaults. Out-of-range values fall back or clamp rather than erroring:
// health policy must never be the reason the daemon refuses to boot.
func ResolveSettings(h config.HealthConfig) Settings {
	s := Settings{
		Enabled:                 true,
		AlertsEnabled:           true,
		ProviderProbe:           false,
		Interval:                5 * time.Minute,
		Cooldown:                time.Hour,
		DiskWarnPercent:         90,
		DiskCriticalPercent:     97,
		MemoryWarnPercent:       92,
		MemoryCriticalPercent:   98,
		BackupWarnAge:           7 * 24 * time.Hour,
		BackupCriticalAge:       30 * 24 * time.Hour,
		RunFailureWindow:        24 * time.Hour,
		RunFailureWarnCount:     3,
		RunFailureCriticalCount: 10,
		PollStale:               3 * time.Minute,
		SchedulerOverdue:        10 * time.Minute,
	}
	if h.Enabled != nil {
		s.Enabled = *h.Enabled
	}
	if h.AlertsEnabled != nil {
		s.AlertsEnabled = *h.AlertsEnabled
	}
	if h.ProviderProbe != nil {
		s.ProviderProbe = *h.ProviderProbe
	}
	if h.IntervalSeconds > 0 {
		s.Interval = time.Duration(h.IntervalSeconds) * time.Second
	}
	if h.CooldownSeconds > 0 {
		s.Cooldown = time.Duration(h.CooldownSeconds) * time.Second
	}
	if h.DiskWarnPercent > 0 && h.DiskWarnPercent < 100 {
		s.DiskWarnPercent = h.DiskWarnPercent
	}
	if h.DiskCriticalPercent > 0 && h.DiskCriticalPercent <= 100 {
		s.DiskCriticalPercent = h.DiskCriticalPercent
	}
	if h.MemoryWarnPercent > 0 && h.MemoryWarnPercent < 100 {
		s.MemoryWarnPercent = h.MemoryWarnPercent
	}
	if h.MemoryCriticalPercent > 0 && h.MemoryCriticalPercent <= 100 {
		s.MemoryCriticalPercent = h.MemoryCriticalPercent
	}
	if h.BackupWarnAgeHours > 0 {
		s.BackupWarnAge = time.Duration(h.BackupWarnAgeHours) * time.Hour
	}
	if h.BackupCriticalAgeHours > 0 {
		s.BackupCriticalAge = time.Duration(h.BackupCriticalAgeHours) * time.Hour
	}
	if h.RunFailureWindowHours > 0 {
		s.RunFailureWindow = time.Duration(h.RunFailureWindowHours) * time.Hour
	}
	if h.RunFailureWarnCount > 0 {
		s.RunFailureWarnCount = h.RunFailureWarnCount
	}
	if h.RunFailureCriticalCount > 0 {
		s.RunFailureCriticalCount = h.RunFailureCriticalCount
	}
	if h.PollStaleSeconds > 0 {
		s.PollStale = time.Duration(h.PollStaleSeconds) * time.Second
	}
	if h.SchedulerOverdueSeconds > 0 {
		s.SchedulerOverdue = time.Duration(h.SchedulerOverdueSeconds) * time.Second
	}
	// Floors and ordering: a one-second poll of the audit chain would
	// burn the box it watches, and a critical threshold below its warn
	// threshold would make warn unreachable.
	if s.Interval < 30*time.Second {
		s.Interval = 30 * time.Second
	}
	if s.Cooldown < time.Minute {
		s.Cooldown = time.Minute
	}
	if s.DiskCriticalPercent < s.DiskWarnPercent {
		s.DiskCriticalPercent = s.DiskWarnPercent
	}
	if s.MemoryCriticalPercent < s.MemoryWarnPercent {
		s.MemoryCriticalPercent = s.MemoryWarnPercent
	}
	if s.BackupCriticalAge < s.BackupWarnAge {
		s.BackupCriticalAge = s.BackupWarnAge
	}
	if s.RunFailureCriticalCount < s.RunFailureWarnCount {
		s.RunFailureCriticalCount = s.RunFailureWarnCount
	}
	return s
}

// ProviderInput is what the caller knows about the active provider. The
// daemon supplies its live selection; the CLI derives it from config.
// Probe, when set and enabled, proves the provider usable without a
// billed call (a models-route GET, or a subscription credential
// resolve); it returns the verdict and a short evidence line.
type ProviderInput struct {
	ID         string
	Model      string
	Configured bool
	Probe      func(ctx context.Context) (Status, string)
}

// PollInput is the Telegram long-poll's live state. Known is false for a
// caller outside the daemon, which can only see the pid file.
type PollInput struct {
	Known             bool
	Running           bool
	LastSuccessAt     time.Time
	LastError         string
	ConsecutiveErrors int
	Detail            string
}

// TunnelInput is the Mini App tunnel's desired and actual state. Desired
// is nil when the caller cannot know it (the CLI): a stopped tunnel is
// then the ordinary idle sleep, not a fault.
type TunnelInput struct {
	Enabled        bool
	DisabledReason string
	Desired        *bool
	Address        string
	Service        string
	BinaryPresent  bool
	Detail         string
}

// SchedulerInput is the scheduler loop's live state, beside the jobs the
// collector reads from disk itself.
type SchedulerInput struct {
	Known   bool
	Running bool
	Error   string
}

// UpdateInput is the cached update answer. Checked is false when no
// check has run in this process; health never starts one itself unless
// the CLI caller explicitly asked for it and filled this in.
type UpdateInput struct {
	Checked   bool
	Available bool
	Latest    string
	Error     string
}

// Runtime is everything only the running daemon (or an explicit CLI
// probe) can know. The zero value is the CLI's view: disk, store, audit,
// backup, companions and config still answer; live loops report what a
// pid file can prove.
type Runtime struct {
	Provider  *ProviderInput
	Poll      PollInput
	Tunnel    *TunnelInput
	Scheduler SchedulerInput
	Update    UpdateInput
	// Sessions, when set, counts stored sessions through the daemon's
	// already-open store. Nil leaves the store check to the filesystem.
	Sessions func() (int, error)
}

// Collector gathers one report. The function fields are the fixture
// seams: tests replace the host readings, production leaves them nil
// for the real ones.
type Collector struct {
	Settings Settings
	Config   *config.Config
	Runtime  Runtime
	Now      func() time.Time

	DiskStat     func(path string) (total, free uint64, ok bool)
	MemoryStat   func() (total, available uint64, ok bool)
	Audit        func(since time.Time) (auditlog.Snapshot, error)
	Backups      func(dir string) ([]backup.Listed, error)
	Jobs         func(path string) ([]scheduler.Job, error)
	Companions   func() []provision.CompanionStatus
	Writable     func(dir string) error
	Claims       func() (int, error)
	ProviderFrom func(cfg *config.Config) ProviderInput
}

// NewCollector builds the production collector for a loaded config.
func NewCollector(cfg *config.Config, runtime Runtime) *Collector {
	return &Collector{
		Settings: ResolveSettings(cfg.Health),
		Config:   cfg,
		Runtime:  runtime,
		Now:      time.Now,
	}
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Collect runs every check and rolls them up. It never fails as a
// whole: a check that cannot answer reports unknown or unhealthy with
// the reason, because "health could not be collected" is itself the
// finding a monitor must not swallow.
func (c *Collector) Collect(ctx context.Context) Report {
	now := c.now()
	checks := []Check{
		c.checkProvider(ctx),
		c.checkPoll(now),
		c.checkTunnel(),
		c.checkDisk(),
		c.checkMemory(),
		c.checkStore(),
		c.checkScheduler(now),
		c.checkCompanions(),
	}
	auditCheck, runsCheck := c.checkAuditAndRuns(now)
	checks = append(checks, auditCheck, c.checkBackup(now), c.checkVersion(), runsCheck)

	report := Report{
		GeneratedAt: now.UTC(),
		Version:     build.Version,
		Checks:      checks,
	}
	worst := StatusHealthy
	for _, check := range checks {
		switch check.Status {
		case StatusHealthy:
			report.Counts.Healthy++
		case StatusDegraded:
			report.Counts.Degraded++
		case StatusUnhealthy:
			report.Counts.Unhealthy++
		case StatusInfo:
			report.Counts.Info++
		default:
			report.Counts.Unknown++
		}
		if check.Status.severity() > worst.severity() {
			worst = check.Status
		}
	}
	// Unknown alone reads as degraded overall: something could not be
	// verified, which the owner should see, without claiming a fault.
	if worst == StatusUnknown {
		worst = StatusDegraded
	}
	report.Status = worst
	return report
}

func (c *Collector) providerInput() ProviderInput {
	if c.Runtime.Provider != nil {
		return *c.Runtime.Provider
	}
	if c.ProviderFrom != nil {
		return c.ProviderFrom(c.Config)
	}
	return providerFromConfig(c.Config)
}

// ProviderAPIKey resolves a provider's key the one way every surface
// agrees on: the profile's own key, then the secret store under the
// provider's name, then the environment.
func ProviderAPIKey(provider config.LLMProvider, providerID string) string {
	if key := strings.TrimSpace(provider.APIKey); key != "" {
		return key
	}
	if stored, err := secret.ProviderAPIKey(providerID); err == nil && stored != "" {
		return stored
	}
	return envs.GetWith("CERAA_API_KEY", "OPENAI_API_KEY")
}

// ProviderConfigured is the one definition of a configured provider,
// shared by doctor, the health collector and the daemon's onboarding
// gate: a subscription profile needs a model (its credential resolves
// from the encrypted store at request time), a plain profile needs
// URL, model, and a key in the profile, the store, or the env.
func ProviderConfigured(provider config.LLMProvider, providerID string) bool {
	if llm.IsSubscription(provider.Subscription) {
		return provider.Model != ""
	}
	return provider.URL != "" && provider.Model != "" && ProviderAPIKey(provider, providerID) != ""
}

// providerFromConfig is the CLI's provider input, derived from the
// config file's selection.
func providerFromConfig(cfg *config.Config) ProviderInput {
	if cfg == nil {
		return ProviderInput{}
	}
	provider := cfg.ActiveLLM()
	input := ProviderInput{
		ID:         cfg.EffectiveProviderID(),
		Model:      provider.Model,
		Configured: ProviderConfigured(provider, cfg.EffectiveProviderID()),
	}
	if input.Configured {
		key := ProviderAPIKey(provider, input.ID)
		input.Probe = func(ctx context.Context) (Status, string) {
			return ProbeProvider(ctx, provider, key)
		}
	}
	return input
}

func (c *Collector) checkProvider(ctx context.Context) Check {
	input := c.providerInput()
	check := Check{ID: "provider", Name: "Provider", Metrics: map[string]any{
		"provider": input.ID, "model": input.Model, "configured": input.Configured,
		"probe_enabled": c.Settings.ProviderProbe,
	}}
	if !input.Configured {
		check.Status = StatusInfo
		check.Summary = "no provider picked yet"
		check.Detail = "pick one in Telegram, or set CERAA_API_URL, CERAA_MODEL and CERAA_API_KEY"
		return check
	}
	if !c.Settings.ProviderProbe || input.Probe == nil {
		check.Status = StatusHealthy
		check.Summary = fmt.Sprintf("%s · %s, ready", input.ID, input.Model)
		if c.Settings.ProviderProbe && input.Probe == nil {
			check.Detail = "I cannot check this provider for free, so this only says it is set up"
		} else {
			check.Detail = "not checked just now (CERAA_HEALTH_PROVIDER_PROBE=1 turns on a free check)"
		}
		return check
	}
	status, evidence := input.Probe(ctx)
	check.Status = status
	check.Metrics["reachable"] = status == StatusHealthy
	switch status {
	case StatusHealthy:
		check.Summary = fmt.Sprintf("%s · %s, answering", input.ID, input.Model)
	case StatusInfo:
		check.Summary = fmt.Sprintf("%s · %s, ready", input.ID, input.Model)
	default:
		check.Summary = fmt.Sprintf("%s · %s, not answering", input.ID, input.Model)
	}
	check.Detail = evidence
	return check
}

func (c *Collector) checkPoll(now time.Time) Check {
	poll := c.Runtime.Poll
	check := Check{ID: "bot_polling", Name: "Telegram", Metrics: map[string]any{
		"running": poll.Running, "consecutive_errors": poll.ConsecutiveErrors,
	}}
	if !poll.Known {
		// The CLI's view: the pid file is all it can prove.
		if poll.Running {
			check.Status = StatusHealthy
			check.Summary = "Ceraa is running"
			check.Detail = firstNonEmpty(poll.Detail, "the Mini App shows whether messages are still coming through")
		} else {
			check.Status = StatusDegraded
			check.Summary = "Ceraa is not running"
			check.Detail = firstNonEmpty(poll.Detail, "start it with ceraa start")
		}
		return check
	}
	if !poll.Running {
		check.Status = StatusUnhealthy
		check.Summary = "not listening to Telegram"
		check.Detail = poll.Detail
		return check
	}
	if !poll.LastSuccessAt.IsZero() {
		age := now.Sub(poll.LastSuccessAt)
		check.Metrics["last_success_age_seconds"] = int64(age.Seconds())
		if age > c.Settings.PollStale {
			check.Status = StatusUnhealthy
			check.Summary = "Telegram has gone quiet"
			check.Detail = fmt.Sprintf("last heard from Telegram %s ago, and that is too long", age.Round(time.Second))
			if poll.LastError != "" {
				check.Detail += ". Last problem: " + poll.LastError
			}
			return check
		}
	}
	if poll.ConsecutiveErrors >= 3 {
		check.Status = StatusDegraded
		check.Summary = "Telegram keeps failing"
		check.Detail = fmt.Sprintf("failed %d times in a row. Last problem: %s", poll.ConsecutiveErrors, poll.LastError)
		return check
	}
	check.Status = StatusHealthy
	check.Summary = "connected and listening"
	if poll.LastSuccessAt.IsZero() {
		check.Detail = "still connecting"
	}
	return check
}

// TunnelVerdict is the one tunnel health derivation, shared by the
// daemon collector, doctor and the Mini App health surface. The three
// used to derive it separately and disagreed on the same input: daemon
// health reported a dead desired tunnel as healthy (a recorded origin
// counted as connected) while doctor warned, so the alert machine
// never saw the fault. A recorded address alone is not connected; the
// service state decides, and desired-but-down outranks everything
// except disabled and deliberate sleep.
func TunnelVerdict(tunnel TunnelInput) (Status, string) {
	switch {
	case !tunnel.Enabled:
		return StatusHealthy, "Mini App link is off"
	case tunnel.Desired != nil && !*tunnel.Desired:
		// On-demand sleep is the design, not a fault.
		return StatusHealthy, "Mini App link is asleep until you use it"
	case tunnel.Service == "connected":
		if tunnel.Address != "" {
			return StatusHealthy, "Mini App link is up at " + tunnel.Address
		}
		return StatusHealthy, "Mini App link is up"
	case tunnel.Desired != nil && *tunnel.Desired:
		return StatusDegraded, "Mini App link should be up but is not connected"
	case !tunnel.BinaryPresent:
		return StatusInfo, "Mini App link helper is not installed yet"
	default:
		// CLI view of a stopped service: idle sleep after boot provisioning.
		return StatusHealthy, "Mini App link sets itself up when Ceraa starts and sleeps when idle"
	}
}

func (c *Collector) checkTunnel() Check {
	tunnel := c.Runtime.Tunnel
	check := Check{ID: "tunnel", Name: "Mini App link"}
	if tunnel == nil {
		check.Status = StatusUnknown
		check.Summary = "could not tell about the Mini App link"
		return check
	}
	check.Metrics = map[string]any{
		"enabled": tunnel.Enabled, "service": tunnel.Service,
		"binary_present": tunnel.BinaryPresent,
	}
	if tunnel.Desired != nil {
		check.Metrics["desired"] = *tunnel.Desired
	}
	if tunnel.Address != "" {
		check.Metrics["address"] = tunnel.Address
	}
	check.Detail = tunnel.Detail
	check.Status, check.Summary = TunnelVerdict(*tunnel)
	if check.Detail == "" && !tunnel.Enabled {
		check.Detail = tunnel.DisabledReason
	}
	if check.Detail == "" && check.Status == StatusInfo {
		check.Detail = "it sets itself up the first time the link starts"
	}
	return check
}

func (c *Collector) checkDisk() Check {
	dir := paths.DataDir()
	check := Check{ID: "disk", Name: "Disk space", Metrics: map[string]any{"data_dir": dir}}
	writable := c.Writable
	if writable == nil {
		writable = probeWritable
	}
	if err := writable(dir); err != nil {
		check.Status = StatusUnhealthy
		check.Summary = "Ceraa cannot write to its folder"
		check.Detail = err.Error()
		return check
	}
	stat := c.DiskStat
	if stat == nil {
		stat = diskStat
	}
	total, free, ok := stat(dir)
	if !ok || total == 0 {
		check.Status = StatusUnknown
		check.Summary = "Ceraa can write to its folder, but I cannot tell how much space is free here"
		return check
	}
	usedPercent := 100 * float64(total-free) / float64(total)
	check.Metrics["total_bytes"] = total
	check.Metrics["free_bytes"] = free
	check.Metrics["used_percent"] = usedPercent
	summary := fmt.Sprintf("%.0f%% used, %s free", usedPercent, humanBytes(free))
	switch {
	case usedPercent >= c.Settings.DiskCriticalPercent:
		check.Status = StatusUnhealthy
		check.Summary = "disk nearly full, " + summary
	case usedPercent >= c.Settings.DiskWarnPercent:
		check.Status = StatusDegraded
		check.Summary = "disk filling up, " + summary
	default:
		check.Status = StatusHealthy
		check.Summary = summary
	}
	check.Detail = dir
	return check
}

func (c *Collector) checkMemory() Check {
	check := Check{ID: "memory", Name: "Computer memory"}
	stat := c.MemoryStat
	if stat == nil {
		stat = memoryStat
	}
	total, available, ok := stat()
	if !ok || total == 0 {
		check.Status = StatusUnknown
		check.Summary = "I cannot tell how much memory this computer has free"
		return check
	}
	if available > total {
		available = total
	}
	usedPercent := 100 * float64(total-available) / float64(total)
	check.Metrics = map[string]any{
		"total_bytes": total, "available_bytes": available, "used_percent": usedPercent,
	}
	summary := fmt.Sprintf("%.0f%% used, %s available", usedPercent, humanBytes(available))
	switch {
	case usedPercent >= c.Settings.MemoryCriticalPercent:
		check.Status = StatusUnhealthy
		check.Summary = "memory nearly gone, " + summary
	case usedPercent >= c.Settings.MemoryWarnPercent:
		check.Status = StatusDegraded
		check.Summary = "memory getting tight, " + summary
	default:
		check.Status = StatusHealthy
		check.Summary = summary
	}
	return check
}

func (c *Collector) checkStore() Check {
	check := Check{ID: "store", Name: "Memory and chats", Metrics: map[string]any{}}
	var problems []string
	var notes []string

	claims := c.Claims
	if claims == nil {
		claims = func() (int, error) {
			loaded, err := config.LoadClaims(config.ClaimsFile())
			return len(loaded), err
		}
	}
	if count, err := claims(); err != nil {
		problems = append(problems, "saved facts cannot be read: "+err.Error())
	} else {
		check.Metrics["claims"] = count
		notes = append(notes, countPhrase(count, "saved fact", "saved facts"))
	}

	notesDir := config.NotesDir()
	if entries, err := os.ReadDir(notesDir); err == nil {
		check.Metrics["notes"] = len(entries)
		notes = append(notes, countPhrase(len(entries), "note", "notes"))
	} else if !os.IsNotExist(err) {
		problems = append(problems, "notes cannot be read: "+err.Error())
	}

	sessionDir := paths.SessionDir()
	if c.Config != nil && c.Config.SessionFile != "" {
		sessionDir = c.Config.SessionFile
	}
	check.Metrics["session_dir"] = sessionDir
	if c.Runtime.Sessions != nil {
		if count, err := c.Runtime.Sessions(); err != nil {
			problems = append(problems, "chats cannot be read: "+err.Error())
		} else {
			check.Metrics["sessions"] = count
			notes = append(notes, countPhrase(count, "chat", "chats"))
		}
	} else if info, err := os.Stat(sessionDir); err != nil {
		if os.IsNotExist(err) {
			notes = append(notes, "no chats saved yet")
		} else {
			problems = append(problems, "chats cannot be read: "+err.Error())
		}
	} else if !info.IsDir() {
		problems = append(problems, "where chats should live is a file, not a folder")
	}

	if len(problems) > 0 {
		check.Status = StatusUnhealthy
		check.Summary = "something is wrong with memory or chats"
		check.Detail = strings.Join(problems, "; ")
		return check
	}
	check.Status = StatusHealthy
	check.Summary = strings.Join(notes, " · ")
	if check.Summary == "" {
		check.Summary = "memory and chats look fine"
	}
	return check
}

func (c *Collector) checkScheduler(now time.Time) Check {
	check := Check{ID: "scheduler", Name: "Schedules", Metrics: map[string]any{}}
	file := ""
	if c.Config != nil {
		file = c.Config.SchedulerFile
	}
	if file == "" {
		file = filepath.Join(paths.DataDir(), "scheduler.json")
	}
	jobsFn := c.Jobs
	if jobsFn == nil {
		jobsFn = scheduler.ListFile
	}
	jobs, err := jobsFn(file)
	if err != nil {
		check.Status = StatusUnhealthy
		check.Summary = "schedules cannot be read"
		check.Detail = err.Error()
		return check
	}
	overdue, errored, running := 0, 0, 0
	var next time.Time
	for _, job := range jobs {
		switch job.LastStatus {
		case scheduler.StatusError:
			errored++
		case scheduler.StatusRunning:
			running++
		}
		if !job.NextRunAt.IsZero() {
			if next.IsZero() || job.NextRunAt.Before(next) {
				next = job.NextRunAt
			}
			if job.LastStatus != scheduler.StatusRunning && now.Sub(job.NextRunAt) > c.Settings.SchedulerOverdue {
				overdue++
			}
		}
	}
	check.Metrics["jobs"] = len(jobs)
	check.Metrics["overdue"] = overdue
	check.Metrics["last_status_error"] = errored
	check.Metrics["running"] = running
	if !next.IsZero() {
		check.Metrics["next_run_at"] = next.UTC().Format(time.RFC3339)
	}

	runtime := c.Runtime.Scheduler
	if runtime.Known && !runtime.Running {
		check.Status = StatusDegraded
		check.Summary = "schedules are not being watched"
		check.Detail = firstNonEmpty(runtime.Error, "scheduled jobs will not run")
		return check
	}
	if overdue > 0 {
		check.Status = StatusDegraded
		check.Summary = countPhrase(overdue, "scheduled job is late", "scheduled jobs are late")
		check.Detail = "they were due to run a while ago"
		return check
	}
	check.Status = StatusHealthy
	if len(jobs) == 0 {
		check.Summary = "nothing scheduled"
	} else {
		check.Summary = countPhrase(len(jobs), "scheduled job", "scheduled jobs")
		if !next.IsZero() {
			check.Detail = "next one runs " + next.Local().Format("Mon 2 Jan, 15:04")
		}
	}
	return check
}

func (c *Collector) checkCompanions() Check {
	check := Check{ID: "companions", Name: "Helper tools", Metrics: map[string]any{}}
	fn := c.Companions
	if fn == nil {
		fn = provision.CompanionStatuses
	}
	statuses := fn()
	var missing, critical []string
	var ready []string
	for _, status := range statuses {
		check.Metrics[status.Name] = status.OK
		if status.OK {
			ready = append(ready, status.Name)
		} else if status.Library {
			critical = append(critical, status.Name+": "+status.Detail)
		} else {
			missing = append(missing, status.Name+": "+status.Detail)
		}
	}
	switch {
	case len(critical) > 0:
		check.Status = StatusUnhealthy
		check.Summary = "a helper Ceraa needs to save things is missing"
		check.Detail = strings.Join(append(critical, missing...), "; ")
	case len(missing) > 0:
		// Companions provision on first use; not installed yet is a
		// setup state, not a fault. The storage library above stays
		// unhealthy: nothing works without it.
		check.Status = StatusInfo
		check.Summary = "a helper tool is not installed yet"
		check.Detail = strings.Join(missing, "; ")
	default:
		check.Status = StatusHealthy
		check.Summary = strings.Join(ready, " · ") + " ready"
	}
	return check
}

func (c *Collector) checkAuditAndRuns(now time.Time) (Check, Check) {
	audit := Check{ID: "audit_chain", Name: "History check", Metrics: map[string]any{}}
	runs := Check{ID: "recent_runs", Name: "Recent replies", Metrics: map[string]any{
		"window_hours": int(c.Settings.RunFailureWindow.Hours()),
	}}
	fn := c.Audit
	if fn == nil {
		fn = auditlog.HealthSnapshot
	}
	snap, err := fn(now.Add(-c.Settings.RunFailureWindow))
	audit.Metrics["records"] = snap.Count
	audit.Metrics["disabled"] = snap.Disabled
	if snap.Head != "" {
		head := snap.Head
		if len(head) > 12 {
			head = head[:12]
		}
		audit.Metrics["head"] = head
	}
	switch {
	case err != nil:
		audit.Status = StatusUnhealthy
		audit.Summary = "the history does not add up"
		audit.Detail = err.Error()
	case snap.Disabled:
		audit.Status = StatusDegraded
		audit.Summary = "history recording is off"
		audit.Detail = "CERAA_AUDIT_DISABLED is set, so old history is there but nothing new is being written down"
	case snap.Count == 0:
		audit.Status = StatusHealthy
		audit.Summary = "nothing written down yet"
	default:
		audit.Status = StatusHealthy
		audit.Summary = "history adds up across " + countPhrase(snap.Count, "record", "records")
	}

	runs.Metrics["runs"] = snap.RecentRuns
	runs.Metrics["failures"] = snap.RecentRunFailures
	if !snap.LastRunFailureAt.IsZero() {
		runs.Metrics["last_failure_at"] = snap.LastRunFailureAt.UTC().Format(time.RFC3339)
	}
	window := humanDuration(c.Settings.RunFailureWindow)
	switch {
	case err != nil:
		runs.Status = StatusUnknown
		runs.Summary = "cannot tell about recent replies while the history does not add up"
	case snap.Disabled:
		runs.Status = StatusUnknown
		runs.Summary = "cannot tell about recent replies while history recording is off"
	case snap.RecentRunFailures >= c.Settings.RunFailureCriticalCount:
		runs.Status = StatusUnhealthy
		runs.Summary = countPhrase(snap.RecentRunFailures, "reply failed", "replies failed") + " in the last " + window
	case snap.RecentRunFailures >= c.Settings.RunFailureWarnCount:
		runs.Status = StatusDegraded
		runs.Summary = countPhrase(snap.RecentRunFailures, "reply failed", "replies failed") + " in the last " + window
	default:
		runs.Status = StatusHealthy
		if snap.RecentRuns == 0 {
			runs.Summary = "no replies in the last " + window
		} else {
			runs.Summary = countPhrase(snap.RecentRuns, "reply", "replies") + ", " + fmt.Sprint(snap.RecentRunFailures) + " failed, in the last " + window
		}
	}
	return audit, runs
}

func (c *Collector) checkBackup(now time.Time) Check {
	check := Check{ID: "backup", Name: "Backup", Metrics: map[string]any{}}
	dir := backup.BackupDir()
	check.Metrics["backup_dir"] = dir
	fn := c.Backups
	if fn == nil {
		fn = backup.List
	}
	listed, err := fn(dir)
	if err != nil {
		check.Status = StatusDegraded
		check.Summary = "backups cannot be read"
		check.Detail = err.Error()
		return check
	}
	check.Metrics["backups"] = len(listed)
	var newest *backup.Listed
	damaged := 0
	for i := range listed {
		if listed[i].Error != "" || listed[i].Header == nil {
			damaged++
			continue
		}
		if newest == nil || listed[i].Header.CreatedAt.After(newest.Header.CreatedAt) {
			newest = &listed[i]
		}
	}
	check.Metrics["damaged"] = damaged
	if newest == nil {
		if len(listed) == 0 {
			check.Status = StatusInfo
			check.Summary = "no backup yet"
			check.Detail = "make one with ceraa backup create"
		} else {
			check.Status = StatusDegraded
			check.Summary = "no backup can be read"
			check.Detail = countPhrase(len(listed), "backup file is there", "backup files are there") + ", but none of them can be read"
		}
		return check
	}
	age := now.Sub(newest.Header.CreatedAt)
	if age < 0 {
		age = 0
	}
	check.Metrics["newest"] = newest.Name
	check.Metrics["age_hours"] = int64(age.Hours())
	check.Detail = "newest is " + newest.Name + " from " + newest.Header.CreatedAt.Local().Format("Mon 2 Jan, 15:04")
	switch {
	case age >= c.Settings.BackupCriticalAge:
		check.Status = StatusUnhealthy
		check.Summary = "backup is " + humanDuration(age) + " old"
	case age >= c.Settings.BackupWarnAge:
		check.Status = StatusDegraded
		check.Summary = "backup is " + humanDuration(age) + " old"
	case damaged > 0:
		check.Status = StatusDegraded
		check.Summary = "backup " + humanDuration(age) + " old, with " + countPhrase(damaged, "damaged file", "damaged files") + " beside it"
	default:
		check.Status = StatusHealthy
		check.Summary = "backup " + humanDuration(age) + " old"
	}
	return check
}

func (c *Collector) checkVersion() Check {
	update := c.Runtime.Update
	check := Check{ID: "version", Name: "Version", Metrics: map[string]any{
		"version": build.Version, "update_checked": update.Checked,
		"update_available": update.Available,
	}}
	if update.Latest != "" {
		check.Metrics["latest"] = update.Latest
	}
	switch {
	case update.Error != "":
		check.Status = StatusDegraded
		check.Summary = "ceraa " + build.Version + ", and checking for a newer one failed"
		check.Detail = update.Error
	case update.Available:
		check.Status = StatusDegraded
		check.Summary = fmt.Sprintf("ceraa %s, and %s is out", build.Version, update.Latest)
		check.Detail = "run ceraa update when you are ready"
	case update.Checked:
		check.Status = StatusHealthy
		check.Summary = "ceraa " + build.Version + " is the newest"
	default:
		check.Status = StatusHealthy
		check.Summary = "ceraa " + build.Version
		check.Detail = "not checked for a newer one just now"
	}
	return check
}

// probeWritable proves the data directory accepts a write, the way
// doctor does: a temp file created and removed. It never creates the
// directory itself; health observes an install, it does not found one.
func probeWritable(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	file, err := os.CreateTemp(dir, ".health-*")
	if err != nil {
		return err
	}
	name := file.Name()
	_ = file.Close()
	return os.Remove(name)
}

func diskStat(path string) (uint64, uint64, bool) {
	for {
		var st syscall.Statfs_t
		if err := syscall.Statfs(path, &st); err == nil {
			total := uint64(st.Blocks) * uint64(st.Bsize)
			free := uint64(st.Bavail) * uint64(st.Bsize)
			if free > total {
				free = total
			}
			return total, free, total > 0
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0, 0, false
		}
		path = parent
	}
}

// memoryStat reads MemTotal and MemAvailable from /proc/meminfo, the
// same accounting the Mini App system cards use. Elsewhere it reports
// unavailable and the check says unknown rather than inventing a number.
func memoryStat() (uint64, uint64, bool) {
	body, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	vals := map[string]uint64{}
	for _, line := range strings.Split(string(body), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		if n, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
			vals[key] = n * 1024
		}
	}
	total := vals["MemTotal"]
	available, ok := vals["MemAvailable"]
	if !ok {
		available = vals["MemFree"] + vals["Buffers"] + vals["Cached"]
	}
	return total, available, total > 0
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	for _, suffix := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value /= unit
		if value < unit || suffix == "TiB" {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%d B", n)
}

// countPhrase picks the singular or plural in code, so no summary
// ever shows a bracketed plural.
func countPhrase(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func humanDuration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
