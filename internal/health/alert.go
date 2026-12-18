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

// AlertState is the monitor's persisted memory: what the owner was last
// told, so a restart neither re-alerts a standing problem nor forgets a
// recovery it owes. It lives in the data directory at 0600 and carries
// no check details, only statuses and the problem fingerprint.
type AlertState struct {
	LastStatus      Status `json:"last_status,omitempty"`
	LastFingerprint string `json:"last_fingerprint,omitempty"`
	// AlertedFingerprint is the problem set the owner has actually been
	// told about. It differs from LastFingerprint while an alert is
	// pending inside the cooldown.
	AlertedFingerprint string `json:"alerted_fingerprint,omitempty"`
	// Announced separates "the owner was told" from "the monitor saw it
	// while alerts were off": only the first earns a recovery message.
	Announced        bool      `json:"announced,omitempty"`
	LastAlertAt      time.Time `json:"last_alert_at,omitempty"`
	LastTransitionAt time.Time `json:"last_transition_at,omitempty"`
	LastReportAt     time.Time `json:"last_report_at,omitempty"`
	// Pending marks a transition the cooldown suppressed. The next
	// collection after the cooldown sends it if the problem still
	// stands, so suppression delays an alert instead of dropping it.
	Pending bool `json:"pending,omitempty"`
}

// Alert is one owner notification the monitor should send.
type Alert struct {
	Kind   string // "degraded", "unhealthy", or "recovered"
	Report Report
	Text   string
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
// to send now, if any. The caller marks delivery with MarkAlertSent:
// until then the alert stays pending, so a failed DM retries on the
// next collection instead of being recorded as told.
//
// Policy:
//   - Entering degraded or unhealthy alerts; worsening alerts again.
//   - The same problem set never re-alerts (fingerprint dedupe).
//   - A changed problem set at the same severity alerts only outside
//     the cooldown; inside it, the alert pends.
//   - Recovering to healthy alerts only if the owner was told about
//     the problem. A problem that came and went inside one cooldown
//     was never announced, so its recovery is silent too.
//   - Improving from unhealthy to degraded is not announced on its
//     own; the recovery message closes the incident.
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
			return next, &Alert{Kind: "recovered", Report: report, Text: alertText("recovered", report)}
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
		// came back before it sent. The incident never closed in the
		// owner's view, so there is nothing new to announce.
		next.Pending = false
		return next, nil
	}
	if report.Status.severity() < previous.severity() {
		// Improving but not recovered: fold the new problem set into
		// the told set silently. The recovery message closes the
		// incident; a "still degraded, differently" DM is noise.
		next.AlertedFingerprint = fingerprint
		next.Pending = false
		return next, nil
	}
	worsened := report.Status.severity() > previous.severity() && previous != StatusHealthy
	entered := previous == StatusHealthy
	// Worsening and first entry bypass the cooldown: the owner should
	// hear "it got worse" now, not after a quiet period meant for
	// repeats. A same-severity change of problem set waits.
	if !entered && !worsened && cooldownActive {
		next.Pending = true
		return next, nil
	}
	next.Pending = true
	kind := string(report.Status)
	return next, &Alert{Kind: kind, Report: report, Text: alertText(kind, report)}
}

// MarkAlertSent records a delivered alert: the fingerprint becomes the
// told set (empty for a recovery) and the cooldown restarts.
func MarkAlertSent(state AlertState, alert *Alert, now time.Time) AlertState {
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

// alertText renders the owner DM: the verdict, then each problem on its
// own line. Plain text, no markup for a model name or path to break.
func alertText(kind string, report Report) string {
	var b strings.Builder
	switch kind {
	case "recovered":
		b.WriteString("✅ Ceraa health recovered: all checks healthy.")
	case "unhealthy":
		b.WriteString("🔴 Ceraa health is unhealthy.")
	default:
		b.WriteString("🟠 Ceraa health is degraded.")
	}
	for _, problem := range report.Problems() {
		fmt.Fprintf(&b, "\n• %s: %s", problem.Name, problem.Summary)
		if problem.Detail != "" {
			fmt.Fprintf(&b, " (%s)", problem.Detail)
		}
	}
	if kind != "recovered" {
		b.WriteString("\nRun `ceraa health` for the full report.")
	}
	return b.String()
}
