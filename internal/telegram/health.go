package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/auditlog"
	"ceraa/internal/config"
	"ceraa/internal/health"
	"ceraa/internal/logger"
	"ceraa/internal/miniapp"
)

// The health monitor: a slow loop inside the daemon that collects the
// same report `ceraa health` prints and DMs the owner when the verdict
// changes. It is deliberately boring: one collection per interval
// (5 minutes by default), alerts only on state transitions with a
// persisted fingerprint and cooldown, no telemetry anywhere. The state
// file is what makes a restart neither re-alert a standing problem nor
// forget a recovery.

// pollHealth is the long-poll loop's live state for the health report.
// The loop beats it on every attempt and success; the collector reads
// staleness from the last success, which is the signal a wedged loop
// cannot fake.
var pollHealth = struct {
	mu                sync.Mutex
	running           bool
	lastSuccessAt     time.Time
	lastError         string
	consecutiveErrors int
}{}

func notePollStarted() {
	pollHealth.mu.Lock()
	pollHealth.running = true
	pollHealth.mu.Unlock()
}

func notePollSuccess() {
	pollHealth.mu.Lock()
	pollHealth.running = true
	pollHealth.lastSuccessAt = time.Now()
	pollHealth.lastError = ""
	pollHealth.consecutiveErrors = 0
	pollHealth.mu.Unlock()
}

func notePollError(err error) {
	pollHealth.mu.Lock()
	pollHealth.running = true
	pollHealth.consecutiveErrors++
	if err != nil {
		pollHealth.lastError = err.Error()
	}
	pollHealth.mu.Unlock()
}

func pollHealthInput() health.PollInput {
	pollHealth.mu.Lock()
	defer pollHealth.mu.Unlock()
	return health.PollInput{
		Known:             true,
		Running:           pollHealth.running,
		LastSuccessAt:     pollHealth.lastSuccessAt,
		LastError:         pollHealth.lastError,
		ConsecutiveErrors: pollHealth.consecutiveErrors,
	}
}

// schedulerHealth is the scheduler loop's live state, set where the
// loop starts and where it stops.
var schedulerHealth = struct {
	mu      sync.Mutex
	running bool
	err     string
}{}

func noteSchedulerRunning() {
	schedulerHealth.mu.Lock()
	schedulerHealth.running = true
	schedulerHealth.err = ""
	schedulerHealth.mu.Unlock()
}

func noteSchedulerStopped(err error) {
	schedulerHealth.mu.Lock()
	schedulerHealth.running = false
	if err != nil {
		schedulerHealth.err = err.Error()
	}
	schedulerHealth.mu.Unlock()
}

func schedulerHealthInput() health.SchedulerInput {
	schedulerHealth.mu.Lock()
	defer schedulerHealth.mu.Unlock()
	return health.SchedulerInput{
		Known:   true,
		Running: schedulerHealth.running,
		Error:   schedulerHealth.err,
	}
}

// collectDaemonHealth builds the report from inside the daemon: live
// provider selection, poll freshness, tunnel desire, scheduler loop,
// and the cached update answer. The Mini App route and the monitor both
// read through here so they cannot disagree.
func collectDaemonHealth(ctx context.Context, surface *miniapp.Server) (health.Report, error) {
	cfg, err := config.Load()
	if err != nil {
		return health.Report{}, fmt.Errorf("load config: %w", err)
	}
	providerID := defaultState.provider()
	provider := activeProviderConfig(cfg, providerID)
	providerInput := &health.ProviderInput{
		ID:         providerID,
		Model:      provider.Model,
		Configured: providerConfigured(cfg),
	}
	if providerInput.Configured && !llm.IsSubscription(provider.Subscription) && provider.URL != "" {
		url, key := provider.URL, provider.APIKey
		providerInput.Probe = func(ctx context.Context) (bool, string) {
			return health.ProbeModels(ctx, url, key)
		}
	}

	var tunnel *health.TunnelInput
	if surface != nil {
		snapshot := surface.TunnelSnapshot()
		tunnel = &snapshot
	} else {
		status := miniapp.TunnelDoctorStatus()
		tunnel = &health.TunnelInput{
			Enabled:        status.Enabled,
			DisabledReason: status.DisabledReason,
			Service:        status.Service,
			BinaryPresent:  status.Binary != "",
			Detail:         status.BinaryNote,
		}
		if status.Service == "connected" {
			tunnel.Address = status.Origin
		}
	}

	update, checked := lastUpdateResult()
	runtime := health.Runtime{
		Provider:  providerInput,
		Poll:      pollHealthInput(),
		Tunnel:    tunnel,
		Scheduler: schedulerHealthInput(),
		Update: health.UpdateInput{
			Checked:   checked,
			Available: checked && update.Available,
			Latest:    update.Latest,
		},
		Sessions: func() (int, error) {
			store, err := configuredStore()
			if err != nil {
				return 0, err
			}
			ids, err := store.ListTopLevel()
			return len(ids), err
		},
	}
	return health.NewCollector(cfg, runtime).Collect(ctx), nil
}

// startHealthMonitor launches the alert loop for the daemon's lifetime.
// The first collection waits for boot to settle (tunnel handshake,
// provider onboarding state, scheduler recovery) so a starting daemon
// does not alert on its own warm-up.
func startHealthMonitor(ctx context.Context, token string, allowID int64) {
	if allowID <= 0 {
		return
	}
	go func() {
		timer := time.NewTimer(45 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for {
			interval := healthMonitorOnce(ctx, token, allowID)
			timer.Reset(interval)
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
		}
	}()
}

// healthMonitorOnce is one monitor cycle; it returns how long to sleep
// before the next. Settings reload every cycle, so a config edit or env
// change applies without a restart.
func healthMonitorOnce(ctx context.Context, token string, allowID int64) time.Duration {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("health monitor: load config: " + err.Error())
		return 5 * time.Minute
	}
	settings := health.ResolveSettings(cfg.Health)
	if !settings.Enabled {
		// Still wake to notice re-enabling, but no faster than needed.
		if settings.Interval > 5*time.Minute {
			return 5 * time.Minute
		}
		return settings.Interval
	}

	miniappMu.Lock()
	surface := miniappServer
	miniappMu.Unlock()
	report, err := collectDaemonHealth(ctx, surface)
	if err != nil {
		logger.Warn("health monitor: collect: " + err.Error())
		return settings.Interval
	}

	now := time.Now()
	statePath := health.StatePath()
	prev := health.LoadAlertState(statePath)
	next, alert := health.EvaluateAlert(prev, report, now, settings.Cooldown, settings.AlertsEnabled)
	if report.Status != prev.LastStatus && prev.LastStatus != "" {
		auditlog.RecordBestEffort(auditlog.Event{
			Type:    "health.transition",
			Actor:   auditlog.Actor{ID: strconv.FormatInt(allowID, 10), Role: "owner", Source: "health"},
			Scope:   "owner",
			Outcome: string(report.Status),
			Summary: "health " + string(prev.LastStatus) + " -> " + string(report.Status),
			Detail:  map[string]string{"fingerprint": report.Fingerprint()},
		})
	}
	if err := health.SaveAlertState(statePath, next); err != nil {
		logger.Warn("health monitor: save state: " + err.Error())
	}
	if alert == nil {
		return settings.Interval
	}
	// Owner DM only, plain text, no topic, no keyboard furniture. A
	// failed send leaves the alert pending in the saved state, so the
	// next cycle retries instead of recording it as told.
	if _, err := sendMessagePayloadThread(token, allowID, 0, alert.Text, "", nil); err != nil {
		logger.Warn("health monitor: owner alert failed: " + err.Error())
		return settings.Interval
	}
	next = health.MarkAlertSent(next, alert, time.Now())
	if err := health.SaveAlertState(statePath, next); err != nil {
		logger.Warn("health monitor: save state after alert: " + err.Error())
	}
	logger.Info("health monitor: owner alerted (" + alert.Kind + "): " +
		strings.ReplaceAll(report.Fingerprint(), ",", " "))
	return settings.Interval
}
