package telegram

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ceraa/harness/scheduler"
	"ceraa/internal/config"
	"ceraa/internal/metrics"
	"ceraa/internal/proactivity"
)

// Metrics and rhythm wiring. The records and guardrails live in
// internal/metrics; this file is the Telegram face: the owner
// /rhythm and /metrics commands, and the fire-time draft delivery.
//
// A rhythm job never runs the agent. At fire time the draft is
// generated deterministically from audit, health, scheduler jobs,
// and sourced metrics, checked against quiet hours, the daily cap,
// and the once-a-day rule, then delivered to the owner chat only.
// Draft-only means exactly that: nothing is sent to anyone else, and
// no number in the draft is invented by a model.

func metricsService() (*metrics.Service, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return &metrics.Service{
		Path:          metrics.DefaultPath(),
		OwnerID:       ownerID(),
		SchedulerFile: cfg.SchedulerFile,
	}, nil
}

// isRhythmJob reports whether a scheduled job is a rhythm draft.
func isRhythmJob(job scheduler.Job) (string, bool) {
	return metrics.KindFromJobID(job.ID)
}

// runRhythmJob delivers one rhythm draft to the owner, or records
// why it was skipped (quiet hours, cap, already delivered, off).
// A skip is a successful scheduler outcome with the reason logged in
// the returned error text only when delivery itself failed.
func runRhythmJob(token string, job scheduler.Job) error {
	kind, ok := isRhythmJob(job)
	if !ok {
		return fmt.Errorf("not a rhythm job: %s", job.ID)
	}
	svc, err := metricsService()
	if err != nil {
		return err
	}
	decision := svc.ClaimDelivery(kind, time.Now())
	if !decision.Allow {
		// Quiet hours and caps are the feature working, not a
		// failure; the job stays for its next scheduled day.
		return nil
	}
	inputs, err := svc.GatherInputs(kind, nil)
	if err != nil {
		return err
	}
	if report, err := collectDaemonHealth(context.Background(), nil); err == nil {
		inputs.Health = &report
	}
	inputs.FollowThrough = proactivity.DigestLines(kind, time.Now())
	draft := metrics.BuildDraft(inputs)
	chatID := job.ChatID
	if chatID == 0 {
		chatID = ownerID()
	}
	if chatID == 0 {
		return fmt.Errorf("rhythm draft has no owner chat to deliver to")
	}
	send(token, chatID, draft)
	return nil
}

func rhythmStatusText(plan metrics.RhythmPlan) string {
	var b strings.Builder
	if plan.Applied {
		b.WriteString("Rhythm applied.\n")
	} else {
		b.WriteString("Rhythm (opt-in, draft only):\n")
	}
	cfg := plan.Config
	for _, kind := range []string{metrics.RhythmMorning, metrics.RhythmEvening, metrics.RhythmMistake} {
		state := "off"
		if cfg.Enabled[kind] {
			state = "on"
		}
		when := cfg.Times[kind] + " " + cfg.Timezone
		if kind == metrics.RhythmMistake {
			when = "Sundays " + when
		}
		fmt.Fprintf(&b, "\n%s: %s, %s", kind, state, when)
	}
	fmt.Fprintf(&b, "\nQuiet hours %s-%s, at most %d draft(s) a day.", cfg.QuietStart, cfg.QuietEnd, cfg.DailyCap)
	for _, job := range plan.Jobs {
		fmt.Fprintf(&b, "\nNext %s: %s", job.ID, job.NextRunAt.Format("2006-01-02 15:04 UTC"))
	}
	b.WriteString("\n\nPreview a change: /rhythm preview morning,evening Asia/Tokyo")
	b.WriteString("\nApply it: /rhythm apply morning,evening Australia/Sydney")
	b.WriteString("\nTurn off: /rhythm apply none")
	b.WriteString("\nDraft now: /rhythm draft morning")
	b.WriteString("\nDrafts cite audit, health, jobs, and sourced metrics, and go to you only.")
	return b.String()
}

// parseRhythmArgs reads "<kinds> [timezone]" where kinds is a
// comma list or none. The timezone defaults to the one the Mini App
// reported for the owner chat, then the stored config.
func parseRhythmArgs(parts []string, current metrics.RhythmConfig, chatID int64) metrics.RhythmConfig {
	cfg := current
	if len(parts) > 0 {
		cfg.Enabled = map[string]bool{}
		for _, kind := range strings.Split(parts[0], ",") {
			kind = strings.TrimSpace(kind)
			if kind != "" && kind != "none" && kind != "off" {
				cfg.Enabled[kind] = true
			}
		}
	}
	if len(parts) > 1 {
		cfg.Timezone = parts[1]
	} else if cfg.Timezone == "" || cfg.Timezone == "UTC" {
		if tz := defaultState.timezone(chatID); tz != "" {
			cfg.Timezone = tz
		}
	}
	return cfg
}

// handleRhythmCommand is owner-only by construction: it runs in the
// owner private chat path, and the service re-checks the owner id.
func handleRhythmCommand(token string, chatID int64, text string) {
	svc, err := metricsService()
	if err != nil {
		send(token, chatID, "Rhythm unavailable: "+err.Error())
		return
	}
	parts := strings.Fields(text)
	current, err := svc.Rhythm(ownerID())
	if err != nil {
		send(token, chatID, "Rhythm unavailable: "+err.Error())
		return
	}
	if len(parts) == 1 {
		plan, err := svc.Preview(ownerID(), current)
		if err != nil {
			send(token, chatID, "Rhythm unavailable: "+err.Error())
			return
		}
		send(token, chatID, rhythmStatusText(plan))
		return
	}
	switch parts[1] {
	case "preview":
		plan, err := svc.Preview(ownerID(), parseRhythmArgs(parts[2:], current, chatID))
		if err != nil {
			send(token, chatID, "Rhythm preview failed: "+err.Error())
			return
		}
		send(token, chatID, "Preview (nothing scheduled yet):\n\n"+rhythmStatusText(plan))
	case "apply":
		// Typing the apply command with the kinds named is the
		// owner's confirmation; preview is the step before it.
		plan, err := svc.Apply(ownerID(), parseRhythmArgs(parts[2:], current, chatID), true)
		if err != nil {
			send(token, chatID, "Rhythm apply failed: "+err.Error())
			return
		}
		send(token, chatID, rhythmStatusText(plan))
	case "draft":
		kind := metrics.RhythmMorning
		if len(parts) > 2 {
			kind = parts[2]
		}
		inputs, err := svc.GatherInputs(kind, nil)
		if err != nil {
			send(token, chatID, "Draft failed: "+err.Error())
			return
		}
		if report, err := collectDaemonHealth(context.Background(), nil); err == nil {
			inputs.Health = &report
		}
		inputs.FollowThrough = proactivity.DigestLines(kind, time.Now())
		send(token, chatID, metrics.BuildDraft(inputs))
	default:
		send(token, chatID, "Usage: /rhythm, /rhythm preview morning,evening <IANA timezone e.g. Africa/Lagos, Europe/Berlin, America/Toronto, Asia/Tokyo, Australia/Sydney>, /rhythm apply morning,evening <timezone>, /rhythm apply none, /rhythm draft morning")
	}
}

// handleMetricsCommand shows the cited owner-scope report. Recording
// a metric needs its source fields, which belong in the CLI or Mini
// App form, not a chat line.
func handleMetricsCommand(token string, chatID int64, text string) {
	svc, err := metricsService()
	if err != nil {
		send(token, chatID, "Metrics unavailable: "+err.Error())
		return
	}
	parts := strings.Fields(text)
	var expected []string
	if len(parts) > 1 {
		expected = strings.Split(parts[1], ",")
	}
	report, err := svc.ReportFor(ownerID(), "owner", "Sourced metrics", expected)
	if err != nil {
		send(token, chatID, "Metrics unavailable: "+err.Error())
		return
	}
	send(token, chatID, report.Text+"\n\nAdd one with its source: ceraa metrics add, or the Mini App Metrics card.")
}
