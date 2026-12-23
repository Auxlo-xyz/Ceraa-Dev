package health

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/internal/atomicfile"
	"ceraa/internal/paths"
)

// AlertState is the monitor's persisted memory: what was last recorded
// in the daemon log, so a restart neither re-logs a standing problem nor
// forgets a recovery transition. It lives in the data directory at 0600 and carries
// no check details, only statuses and the problem fingerprint.
type AlertState struct {
	LastStatus      Status `json:"last_status,omitempty"`
	LastFingerprint string `json:"last_fingerprint,omitempty"`
	// AlertedFingerprint is the problem set already recorded in the log.
	// It differs from LastFingerprint while a transition is pending
	// inside the cooldown.
	AlertedFingerprint string `json:"alerted_fingerprint,omitempty"`
	// Announced separates "the transition was logged" from "the monitor
	// saw it while log alerts were off": only the first earns a recovery
	// log line.
	Announced        bool      `json:"announced,omitempty"`
	LastAlertAt      time.Time `json:"last_alert_at,omitempty"`
	LastTransitionAt time.Time `json:"last_transition_at,omitempty"`
	LastReportAt     time.Time `json:"last_report_at,omitempty"`
	// Pending marks a transition the cooldown suppressed. The next
	// collection after the cooldown logs it if the problem still stands,
	// so suppression delays the log line instead of dropping it.
	Pending bool `json:"pending,omitempty"`
}

// Alert is one health transition the monitor should record in the
// daemon log. Health alerts never render in Telegram chat; the full
// report stays available through the Mini App, doctor, and ceraa health.
type Alert struct {
	Kind    string // "degraded", "unhealthy", or "recovered"
	Report  Report
	LogText string
}

// StatePath is where the alert state persists.
func StatePath() string {
	return filepath.Join(paths.DataDir(), "health-state.json")
}

// LoadAlertState reads the persisted state. A missing or damaged file
// is a fresh state, not an error: the worst case is one repeated alert,
// which beats a monitor that refuses to run.
func LoadAlertState(path string) AlertState {
	var state AlertState
	if err := atomicfile.LoadJSON(path, &state); err != nil {
		return AlertState{}
	}
	return state
}

// SaveAlertState persists the state atomically at 0600.
func SaveAlertState(path string, state AlertState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteJSON(path, state, 0o600)
}

// EvaluateAlert is the transition policy, pure so it can be tested
// against a clock. It returns the next state to persist and the alert
// to log now, if any. The caller marks recording with
// MarkAlertRecorded; until then the alert stays pending.
//
// Policy:
//   - Entering degraded or unhealthy alerts; worsening alerts again.
//   - The same problem set never re-alerts (fingerprint dedupe).
//   - A changed problem set at the same severity alerts only outside
//     the cooldown; inside it, the alert pends.
//   - Recovering to healthy alerts only if the problem transition was
//     logged. A problem that came and went inside one cooldown was
//     never announced, so its recovery is silent too.
//   - Improving from unhealthy to degraded is not announced on its
//     own; the recovery log line closes the incident.
func EvaluateAlert(prev AlertState, report Report, now time.Time, cooldown time.Duration, alertsEnabled bool) (AlertState, *Alert) {
	next := prev
	next.LastReportAt = now
	fingerprint := report.Fingerprint()
	previous := prev.LastStatus
	if previous == "" {
		previous = StatusHealthy
	}
	if report.Status != previous {
		next.LastTransitionAt = now
	}
	next.LastStatus = report.Status
	next.LastFingerprint = fingerprint

	if !alertsEnabled {
		// Tracking continues so re-enabling alerts does not replay a
		// standing problem as if it were new.
		if fingerprint != prev.AlertedFingerprint {
			next.Announced = false
		}
		if report.Status == StatusHealthy {
			next.Announced = false
		}
		next.AlertedFingerprint = fingerprint
		next.Pending = false
		return next, nil
	}

	cooldownActive := !prev.LastAlertAt.IsZero() && now.Sub(prev.LastAlertAt) < cooldown

	if report.Status == StatusHealthy {
		wasTold := prev.Announced && prev.AlertedFingerprint != ""
		next.Pending = false
		if wasTold && (previous != StatusHealthy || prev.Pending) {
			if cooldownActive {
				next.Pending = true
				return next, nil
			}
			return next, &Alert{Kind: "recovered", Report: report, LogText: alertLogText("recovered", report)}
		}
		// A pending recovery whose problem already cleared, or a
		// healthy report after a silent problem: nothing owed.
		next.AlertedFingerprint = ""
		next.Announced = false
		return next, nil
	}

	// Non-healthy. Already told about exactly this problem set?
	if fingerprint == prev.AlertedFingerprint && !prev.Pending {
		return next, nil
	}
	if fingerprint == prev.AlertedFingerprint && previous == StatusHealthy {
		// The recovery was pended by the cooldown and the same problem
		// came back before it logged. The incident never closed in the
		// log, so there is nothing new to announce.
		next.Pending = false
		return next, nil
	}
	if report.Status.severity() < previous.severity() {
		// Improving but not recovered: fold the new problem set into
		// the recorded set silently. The recovery log line closes the
		// incident; a "still degraded, differently" line is noise.
		next.AlertedFingerprint = fingerprint
		next.Pending = false
		return next, nil
	}
	worsened := report.Status.severity() > previous.severity() && previous != StatusHealthy
	entered := previous == StatusHealthy
	// Worsening and first entry bypass the cooldown so the log records
	// "it got worse" now, not after a quiet period meant for repeats.
	// A same-severity change of problem set waits.
	if !entered && !worsened && cooldownActive {
		next.Pending = true
		return next, nil
	}
	next.Pending = true
	kind := string(report.Status)
	return next, &Alert{Kind: kind, Report: report, LogText: alertLogText(kind, report)}
}

// MarkAlertRecorded records a logged alert: the fingerprint becomes
// the recorded set (empty for a recovery) and the cooldown restarts.
func MarkAlertRecorded(state AlertState, alert *Alert, now time.Time) AlertState {
	if alert == nil {
		return state
	}
	state.LastAlertAt = now
	state.Pending = false
	if alert.Kind == "recovered" {
		state.AlertedFingerprint = ""
		state.Announced = false
	} else {
		state.AlertedFingerprint = alert.Report.Fingerprint()
		state.Announced = true
	}
	return state
}

// alertLogText renders one daemon-log line: the verdict, then each
// problem. It is deliberately not chat copy: no emoji, no bullet block,
// and no instruction pushed at the owner. The Mini App, doctor, and
// `ceraa health` carry the full report when the owner goes looking.
func alertLogText(kind string, report Report) string {
	var b strings.Builder
	switch kind {
	case "recovered":
		b.WriteString("health monitor: recovered, all checks healthy")
	case "unhealthy":
		b.WriteString("health monitor: unhealthy")
	default:
		b.WriteString("health monitor: degraded")
	}
	for _, problem := range report.Problems() {
		fmt.Fprintf(&b, "; %s: %s", problem.Name, problem.Summary)
		if problem.Detail != "" {
			fmt.Fprintf(&b, " (%s)", problem.Detail)
		}
	}
	return b.String()
}
