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
		return nil, 0, fmt.Errorf("load config: %w", err)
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
	Short: "Sourced metrics: every number carries its source",
	Long: `Metric records hold value, unit, period, a source reference
(file, url, tool, session, or audit id), who computed it, confidence,
and freshness. A record without a source is refused. Reports cite
the source beside every number, mark stale observations, and flag
expected metrics with no record instead of estimating them.`,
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
	Short: "List sourced metric records in a scope",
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
		fmt.Fprintln(out, "no sourced metrics yet; add one with: ceraa metrics add --name Revenue --value 1250 --unit USD --period 2026-W51 --source-kind file --source-ref books/dec.csv --computed-by spreadsheet")
		return nil
	}
	for _, rec := range records {
		fmt.Fprintf(out, "%s  %s: %s %s (%s) scope=%s %s %s\n",
			rec.ID, rec.Name, metrics.FormatValue(rec.Value), rec.Unit, rec.Period.Label,
			rec.Scope, rec.Freshness, rec.Citation(time.Now()))
		for _, issue := range rec.Issues {
			fmt.Fprintf(out, "  flagged: %s\n", issue)
		}
	}
	return nil
}

var metricsAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Record a metric with its source (source is required)",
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
					return fmt.Errorf("--observed must be RFC3339 or YYYY-MM-DD")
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
		fmt.Fprintf(cmd.OutOrStdout(), "recorded %s: %s %s (%s) %s\n",
			rec.ID, metrics.FormatValue(rec.Value), rec.Unit, rec.Period.Label, rec.Citation(time.Now()))
		return nil
	},
}

var metricsReportCmd = &cobra.Command{
	Use:   "report",
	Short: "Render the cited metrics report for a scope",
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
	Short: "Delete a metric record (needs --confirm)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !mFlags.confirm {
			return fmt.Errorf("delete requires --confirm")
		}
		svc, owner, err := metricsService()
		if err != nil {
			return err
		}
		if err := svc.Delete(owner, args[0]); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "deleted %s\n", args[0])
		return nil
	},
}

// --- Rhythm -----------------------------------------------------------

var rhythmCmd = &cobra.Command{
	Use:   "rhythm",
	Short: "Proactive rhythm: morning plan, evening and mistake reviews",
	Long: `Opt-in drafts on a schedule: morning plan, evening review, and a
weekly mistake review. Preview shows exactly what would be planted;
apply needs --confirm and is idempotent. Drafts are generated from
audit, health, scheduler jobs, and sourced metrics, cite every
number, respect quiet hours and a daily cap, and are delivered to
the owner only. Nothing is sent to anyone else.`,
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
		fmt.Fprintln(out, "Rhythm applied.")
	} else {
		fmt.Fprintln(out, "Rhythm preview (nothing scheduled yet).")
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
		fmt.Fprintf(out, "  job %s cron %q next %s\n", job.ID, job.Cron, job.NextRunAt.Format(time.RFC3339))
	}
	for _, note := range plan.Notes {
		fmt.Fprintln(out, note)
	}
	if !plan.Applied {
		fmt.Fprintln(out, "Confirm with the same flags plus: ceraa rhythm apply --confirm")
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
	Short: "Preview a rhythm change without scheduling anything",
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
	Short: "Apply a previewed rhythm (needs --confirm, idempotent)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !mFlags.confirm {
			return fmt.Errorf("apply requires --confirm; preview first with: ceraa rhythm preview")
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
	Short: "Generate one rhythm draft now (draft only, sends nothing)",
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
	metricsListCmd.Flags().StringVar(&mFlags.scope, "scope", "owner", "owner, shared, or telegram-group:<id>")
	metricsReportCmd.Flags().StringVar(&mFlags.scope, "scope", "owner", "owner, shared, or telegram-group:<id>")
	metricsReportCmd.Flags().StringVar(&mFlags.title, "title", "", "report title")
	metricsReportCmd.Flags().StringVar(&mFlags.expect, "expect", "", "comma-separated metric names that must have a sourced record")
	f := metricsAddCmd.Flags()
	f.StringVar(&mFlags.name, "name", "", "metric name")
	f.Float64Var(&mFlags.value, "value", 0, "metric value")
	f.StringVar(&mFlags.unit, "unit", "", "unit, e.g. USD, users, percent")
	f.StringVar(&mFlags.period, "period", "", "period label, e.g. 2026-W51")
	f.StringVar(&mFlags.sourceKind, "source-kind", "", "file, url, tool, session, or audit")
	f.StringVar(&mFlags.sourceRef, "source-ref", "", "source reference a reader can follow back")
	f.StringVar(&mFlags.computedBy, "computed-by", "", "who or what computed the value")
	f.StringVar(&mFlags.confidence, "confidence", "medium", "high, medium, or low")
	f.StringVar(&mFlags.scope, "scope", "owner", "owner, shared, or telegram-group:<id>")
	f.StringVar(&mFlags.observed, "observed", "", "observation time, RFC3339 or YYYY-MM-DD (default now)")
	f.IntVar(&mFlags.maxAgeHours, "max-age-hours", 0, "freshness window in hours; 0 means freshness unknown")
	metricsDeleteCmd.Flags().BoolVar(&mFlags.confirm, "confirm", false, "confirm deletion")
	metricsCmd.AddCommand(metricsListCmd, metricsAddCmd, metricsReportCmd, metricsDeleteCmd)

	for _, c := range []*cobra.Command{rhythmPreviewCmd, rhythmApplyCmd} {
		rf := c.Flags()
		rf.StringVar(&mFlags.enable, "enable", "", "comma-separated kinds to enable: morning,evening,mistake (or none)")
		rf.StringVar(&mFlags.timezone, "timezone", "", "IANA timezone, e.g. Africa/Lagos, Europe/Berlin, America/Toronto, Asia/Tokyo, Australia/Sydney")
		rf.StringVar(&mFlags.morning, "morning", "", "morning plan time HH:MM")
		rf.StringVar(&mFlags.evening, "evening", "", "evening review time HH:MM")
		rf.StringVar(&mFlags.mistake, "mistake", "", "mistake review time HH:MM (Sundays)")
		rf.StringVar(&mFlags.quietStart, "quiet-start", "", "quiet hours start HH:MM")
		rf.StringVar(&mFlags.quietEnd, "quiet-end", "", "quiet hours end HH:MM")
		rf.IntVar(&mFlags.dailyCap, "daily-cap", 0, "max drafts per day, 1-3")
	}
	rhythmApplyCmd.Flags().BoolVar(&mFlags.confirm, "confirm", false, "confirm applying the previewed rhythm")
	rhythmCmd.AddCommand(rhythmPreviewCmd, rhythmApplyCmd, rhythmDraftCmd)
}
