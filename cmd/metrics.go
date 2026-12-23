package cmd

// metrics.go is the operator surface for sourced metrics and the
// proactive rhythm. A number enters only with its source attached;
// reports cite that source beside every number and flag expected
// metrics that have no record. The rhythm is opt-in: preview first,
// apply only with --confirm, draft-only, quiet hours and a daily cap
// enforced at fire time. Operator commands; the agent-shell guard
// refuses them like agents and contextpack.

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"ceraa/internal/config"
	"ceraa/internal/metrics"
	"ceraa/internal/proactivity"
)

func metricsService() (*metrics.Service, int64, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, 0, fmt.Errorf("I could not read your settings, so that did not happen. Check the settings file, then try again. Details: %w", err)
	}
	owner := cfg.Telegram.AllowedUserID
	return &metrics.Service{
		Path:          metrics.DefaultPath(),
		OwnerID:       owner,
		SchedulerFile: cfg.SchedulerFile,
	}, owner, nil
}

var metricsCmd = &cobra.Command{
	Use:   "metrics",
	Short: "Numbers with their sources, so nothing is made up",
	Long: `Each number is kept with where it came from, who worked it
out, how sure you are, and how fresh it is. A number with no source
is refused. Reports show the source beside every number, mark ones
that have gone stale, and say plainly when a number you expected is
missing instead of guessing it.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMetricsList(cmd)
	},
}

var metricsOutput outputFlags

type metricFlags struct {
	name, unit, period, scope string
	value                     float64
	sourceKind, sourceRef     string
	computedBy, confidence    string
	observed                  string
	maxAgeHours               int
	expect, title             string
	confirm                   bool
	enable, timezone          string
	morning, evening, mistake string
	quietStart, quietEnd      string
	dailyCap                  int
}

var mFlags metricFlags

var metricsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your numbers and their sources",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMetricsList(cmd)
	},
}

func runMetricsList(cmd *cobra.Command) error {
	svc, owner, err := metricsService()
	if err != nil {
		return err
	}
	records, err := svc.List(owner, mFlags.scope)
	if err != nil {
		return err
	}
	if metricsOutput.json {
		return writeJSON(cmd.OutOrStdout(), records)
	}
	out := cmd.OutOrStdout()
	if len(records) == 0 {
		fmt.Fprintln(out, "No numbers saved yet. Add one with: ceraa metrics add --name Revenue --value 1250 --unit USD --period 2026-W51 --source-kind file --source-ref books/dec.csv --computed-by spreadsheet")
		return nil
	}
	for _, rec := range records {
		fmt.Fprintf(out, "%s: %s %s (%s), for %s, %s. %s (%s)\n",
			rec.Name, metrics.FormatValue(rec.Value), rec.Unit, rec.Period.Label,
			plainPackScope(rec.Scope), strings.ReplaceAll(rec.Freshness, "_", " "), rec.Citation(time.Now()), rec.ID)
		for _, issue := range rec.Issues {
			fmt.Fprintf(out, "  worth a look: %s\n", issue)
		}
	}
	return nil
}

var metricsAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Save a number with its source. The source is required.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := metricsService()
		if err != nil {
			return err
		}
		var observed time.Time
		if strings.TrimSpace(mFlags.observed) != "" {
			parsed, err := time.Parse(time.RFC3339, mFlags.observed)
			if err != nil {
				if parsed, err = time.Parse("2006-01-02", mFlags.observed); err != nil {
					return fmt.Errorf("--observed needs a date like 2026-12-23, or a full time like 2026-12-23T09:00:00Z")
				}
			}
			observed = parsed
		}
		rec, err := svc.Add(owner, metrics.Input{
			Name: mFlags.name, Value: mFlags.value, Unit: mFlags.unit,
			Period:      metrics.Period{Label: mFlags.period},
			Source:      metrics.Source{Kind: mFlags.sourceKind, Ref: mFlags.sourceRef},
			ComputedBy:  mFlags.computedBy,
			Confidence:  mFlags.confidence,
			Scope:       mFlags.scope,
			ObservedAt:  observed,
			MaxAgeHours: mFlags.maxAgeHours,
		})
		if err != nil {
			return err
		}
		if metricsOutput.json {
			return writeJSON(cmd.OutOrStdout(), rec)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Saved %s: %s %s (%s). %s\n",
			rec.ID, metrics.FormatValue(rec.Value), rec.Unit, rec.Period.Label, rec.Citation(time.Now()))
		return nil
	},
}

var metricsReportCmd = &cobra.Command{
	Use:   "report",
	Short: "Show the numbers report, sources included",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := metricsService()
		if err != nil {
			return err
		}
		report, err := svc.ReportFor(owner, mFlags.scope, mFlags.title, splitCSV(mFlags.expect))
		if err != nil {
			return err
		}
		if metricsOutput.json {
			return writeJSON(cmd.OutOrStdout(), report)
		}
		fmt.Fprintln(cmd.OutOrStdout(), report.Text)
		return nil
	},
}

var metricsDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a saved number (needs --confirm)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !mFlags.confirm {
			return fmt.Errorf("add --confirm if you really want to delete it")
		}
		svc, owner, err := metricsService()
		if err != nil {
			return err
		}
		if err := svc.Delete(owner, args[0]); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s.\n", args[0])
		return nil
	},
}

// --- Rhythm -----------------------------------------------------------

var rhythmCmd = &cobra.Command{
	Use:   "rhythm",
	Short: "Morning plan, evening review, and a weekly look at mistakes",
	Long: `Drafts on a schedule, only if you turn them on: a morning
plan, an evening review, and a weekly look at what went wrong.
Preview shows exactly what would be set up, and nothing is scheduled
until you confirm. Drafts draw on your history, how Ceraa is running,
your scheduled jobs, and your saved numbers, with sources beside
every number. They respect quiet hours and a daily limit, come only
to you, and are never sent to anyone else.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRhythmStatus(cmd)
	},
}

func rhythmProposal(current metrics.RhythmConfig) metrics.RhythmConfig {
	cfg := current
	if cmd := mFlags.enable; strings.TrimSpace(cmd) != "" {
		cfg.Enabled = map[string]bool{}
		for _, kind := range splitCSV(cmd) {
			if kind != "none" && kind != "off" {
				cfg.Enabled[kind] = true
			}
		}
	}
	if cfg.Times == nil {
		cfg.Times = map[string]string{}
	}
	if mFlags.morning != "" {
		cfg.Times[metrics.RhythmMorning] = mFlags.morning
	}
	if mFlags.evening != "" {
		cfg.Times[metrics.RhythmEvening] = mFlags.evening
	}
	if mFlags.mistake != "" {
		cfg.Times[metrics.RhythmMistake] = mFlags.mistake
	}
	if mFlags.timezone != "" {
		cfg.Timezone = mFlags.timezone
	}
	if mFlags.quietStart != "" {
		cfg.QuietStart = mFlags.quietStart
	}
	if mFlags.quietEnd != "" {
		cfg.QuietEnd = mFlags.quietEnd
	}
	if mFlags.dailyCap > 0 {
		cfg.DailyCap = mFlags.dailyCap
	}
	return cfg
}

func printRhythmPlan(cmd *cobra.Command, plan metrics.RhythmPlan) {
	out := cmd.OutOrStdout()
	if plan.Applied {
		fmt.Fprintln(out, "That schedule is on.")
	} else {
		fmt.Fprintln(out, "Preview only. Nothing is scheduled yet.")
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
		fmt.Fprintf(out, "  %-8s %s  %s\n", kind, state, when)
	}
	for _, job := range plan.Jobs {
		fmt.Fprintf(out, "  next runs %s (%s)\n", job.NextRunAt.Local().Format("Mon 2 Jan, 15:04"), job.ID)
	}
	for _, note := range plan.Notes {
		fmt.Fprintln(out, note)
	}
	if !plan.Applied {
		fmt.Fprintln(out, "Happy with that? Run the same again as: ceraa rhythm apply --confirm")
	}
}

func runRhythmStatus(cmd *cobra.Command) error {
	svc, owner, err := metricsService()
	if err != nil {
		return err
	}
	cfg, err := svc.Rhythm(owner)
	if err != nil {
		return err
	}
	plan, err := svc.Preview(owner, cfg)
	if err != nil {
		return err
	}
	if metricsOutput.json {
		return writeJSON(cmd.OutOrStdout(), plan)
	}
	printRhythmPlan(cmd, plan)
	return nil
}

var rhythmPreviewCmd = &cobra.Command{
	Use:   "preview",
	Short: "Preview a schedule change without scheduling anything",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := metricsService()
		if err != nil {
			return err
		}
		current, err := svc.Rhythm(owner)
		if err != nil {
			return err
		}
		plan, err := svc.Preview(owner, rhythmProposal(current))
		if err != nil {
			return err
		}
		if metricsOutput.json {
			return writeJSON(cmd.OutOrStdout(), plan)
		}
		printRhythmPlan(cmd, plan)
		return nil
	},
}

var rhythmApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Turn on a previewed schedule (needs --confirm)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !mFlags.confirm {
			return fmt.Errorf("add --confirm to turn it on. Preview first with: ceraa rhythm preview")
		}
		svc, owner, err := metricsService()
		if err != nil {
			return err
		}
		current, err := svc.Rhythm(owner)
		if err != nil {
			return err
		}
		plan, err := svc.Apply(owner, rhythmProposal(current), true)
		if err != nil {
			return err
		}
		if metricsOutput.json {
			return writeJSON(cmd.OutOrStdout(), plan)
		}
		printRhythmPlan(cmd, plan)
		return nil
	},
}

var rhythmDraftCmd = &cobra.Command{
	Use:   "draft <morning|evening|mistake>",
	Short: "Write one of those drafts now. It sends nothing.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, _, err := metricsService()
		if err != nil {
			return err
		}
		inputs, err := svc.GatherInputs(args[0], nil)
		if err != nil {
			return err
		}
		inputs.FollowThrough = proactivity.DigestLines(args[0], time.Now())
		fmt.Fprintln(cmd.OutOrStdout(), metrics.BuildDraft(inputs))
		return nil
	},
}

func init() {
	metricsListCmd.Flags().StringVar(&mFlags.scope, "scope", "owner", "who it is for: owner, shared, or telegram-group:<id>")
	metricsReportCmd.Flags().StringVar(&mFlags.scope, "scope", "owner", "who it is for: owner, shared, or telegram-group:<id>")
	metricsReportCmd.Flags().StringVar(&mFlags.title, "title", "", "heading for the report")
	metricsReportCmd.Flags().StringVar(&mFlags.expect, "expect", "", "numbers that must be there, separated by commas")
	f := metricsAddCmd.Flags()
	f.StringVar(&mFlags.name, "name", "", "name of the number")
	f.Float64Var(&mFlags.value, "value", 0, "the number itself")
	f.StringVar(&mFlags.unit, "unit", "", "unit, e.g. USD, users, percent")
	f.StringVar(&mFlags.period, "period", "", "which period, e.g. 2026-W51")
	f.StringVar(&mFlags.sourceKind, "source-kind", "", "where it came from: file, url, tool, session, or audit")
	f.StringVar(&mFlags.sourceRef, "source-ref", "", "the exact source, so anyone can follow it back")
	f.StringVar(&mFlags.computedBy, "computed-by", "", "who or what worked it out")
	f.StringVar(&mFlags.confidence, "confidence", "medium", "high, medium, or low")
	f.StringVar(&mFlags.scope, "scope", "owner", "who it is for: owner, shared, or telegram-group:<id>")
	f.StringVar(&mFlags.observed, "observed", "", "when it was observed, like 2026-12-23 (default now)")
	f.IntVar(&mFlags.maxAgeHours, "max-age-hours", 0, "how many hours it stays fresh, 0 if you do not know")
	metricsDeleteCmd.Flags().BoolVar(&mFlags.confirm, "confirm", false, "yes, delete it")
	metricsCmd.AddCommand(metricsListCmd, metricsAddCmd, metricsReportCmd, metricsDeleteCmd)

	for _, c := range []*cobra.Command{rhythmPreviewCmd, rhythmApplyCmd} {
		rf := c.Flags()
		rf.StringVar(&mFlags.enable, "enable", "", "which to turn on: morning, evening, mistake, or none")
		rf.StringVar(&mFlags.timezone, "timezone", "", "timezone, e.g. Africa/Lagos, Europe/Berlin, America/Toronto, Asia/Tokyo, Australia/Sydney")
		rf.StringVar(&mFlags.morning, "morning", "", "morning plan time HH:MM")
		rf.StringVar(&mFlags.evening, "evening", "", "evening review time HH:MM")
		rf.StringVar(&mFlags.mistake, "mistake", "", "mistake review time HH:MM (Sundays)")
		rf.StringVar(&mFlags.quietStart, "quiet-start", "", "quiet hours start HH:MM")
		rf.StringVar(&mFlags.quietEnd, "quiet-end", "", "quiet hours end HH:MM")
		rf.IntVar(&mFlags.dailyCap, "daily-cap", 0, "most drafts per day, 1 to 3")
	}
	rhythmApplyCmd.Flags().BoolVar(&mFlags.confirm, "confirm", false, "yes, turn this schedule on")
	rhythmCmd.AddCommand(rhythmPreviewCmd, rhythmApplyCmd, rhythmDraftCmd)
}
