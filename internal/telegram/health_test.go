package telegram

import (
	"os"
	"strings"
	"testing"
	"time"

	"ceraa/internal/health"
)

// TestHealthMonitorNeverSendsToChat pins the owner's rule: health
// transitions go to the daemon log, Mini App, doctor, and CLI only.
// The monitor file must not regain a Telegram send path.
func TestHealthMonitorNeverSendsToChat(t *testing.T) {
	raw, err := os.ReadFile("health.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	for _, send := range []string{"sendMessage", "send(", "hermesNotify", "codexNotify"} {
		if strings.Contains(source, send) {
			t.Errorf("health monitor contains chat send %q; health must stay log/Mini App/doctor/CLI only", send)
		}
	}
	if !strings.Contains(source, "logger.Warn(alert.LogText)") ||
		!strings.Contains(source, "logger.Info(alert.LogText)") {
		t.Error("health monitor no longer records transitions in the daemon log")
	}
}

// TestRecordHealthAlertMarksRecorded covers the log-only delivery:
// recording a degraded transition stores its fingerprint so the same
// problem is not logged again on the next collection.
func TestRecordHealthAlertMarksRecorded(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 26, 0, 0, time.UTC)
	report := health.Report{Status: health.StatusDegraded, Checks: []health.Check{{
		ID: "tunnel", Name: "Mini App tunnel", Status: health.StatusDegraded,
		Summary: "tunnel should be up but is error",
	}}}
	state, alert := health.EvaluateAlert(health.AlertState{}, report, now, time.Hour, true)
	if alert == nil {
		t.Fatal("degraded transition produced no alert")
	}
	state = recordHealthAlert(state, alert, now)
	if state.Pending || !state.Announced || state.AlertedFingerprint != "tunnel=degraded" {
		t.Errorf("recorded state = %+v", state)
	}
	_, again := health.EvaluateAlert(state, report, now.Add(5*time.Minute), time.Hour, true)
	if again != nil {
		t.Errorf("same problem re-alerted after recording: %+v", again)
	}
}
