package cmd

// audit.go is the operator's window into the audit log: list recent
// events, export them as JSON lines or CSV for a spreadsheet or a
// compliance review, and verify the hash chain. It is an operator
// command; the agent-shell guard refuses it like secret and config, so a
// model cannot read or export the record of its own actions.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"ceraa/internal/auditlog"
)

var auditCmd = &cobra.Command{
	Use:   "audit",
	Short: "Inspect and export the audit log (who asked, which tools ran, what changed)",
	Long: "The audit log is an append-only, hash-chained record of runs, tool\n" +
		"calls, permission decisions and config, group, schedule and\n" +
		"secret-metadata changes. Prompts and arguments are stored as\n" +
		"redacted previews with hashes; secret values never appear.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAuditList(cmd)
	},
}

type auditFilterFlags struct {
	limit   int
	typ     string
	scope   string
	actor   string
	session string
	since   string
}

func (f *auditFilterFlags) add(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.limit, "limit", 50, "most recent events (0 for all)")
	cmd.Flags().StringVar(&f.typ, "type", "", "only this event type")
	cmd.Flags().StringVar(&f.scope, "scope", "", "only this scope (owner, telegram-group:<id>)")
	cmd.Flags().StringVar(&f.actor, "actor", "", "only this actor id")
	cmd.Flags().StringVar(&f.session, "session", "", "only this session id")
	cmd.Flags().StringVar(&f.since, "since", "", "only events at or after this time or date")
}

func (f *auditFilterFlags) filter() (auditlog.Filter, error) {
	filter := auditlog.Filter{
		Limit: f.limit, Type: f.typ, Scope: f.scope,
		ActorID: f.actor, SessionID: f.session,
	}
	if strings.TrimSpace(f.since) != "" {
		since, err := parseAuditTime(f.since)
		if err != nil {
			return filter, err
		}
		filter.Since = since
	}
	return filter, nil
}

func parseAuditTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("--since %q is not an RFC3339 time or YYYY-MM-DD date", raw)
}

var auditListFlags auditFilterFlags
var auditListOutput outputFlags

var auditListCmd = &cobra.Command{
	Use:   "list",
	Short: "Show recent audit events",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAuditList(cmd)
	},
}

func runAuditList(cmd *cobra.Command) error {
	filter, err := auditListFlags.filter()
	if err != nil {
		return err
	}
	events, err := auditlog.Read(filter)
	if err != nil {
		return err
	}
	if auditListOutput.json {
		return writeJSON(cmd.OutOrStdout(), events)
	}
	out := cmd.OutOrStdout()
	if len(events) == 0 {
		fmt.Fprintln(out, "no audit events recorded yet ("+auditlog.Path()+")")
		return nil
	}
	for _, e := range events {
		line := fmt.Sprintf("%d  %s  %s  %s/%s", e.Seq,
			e.Time.UTC().Format("2006-01-02 15:04:05Z"), e.Type, e.Actor.Role, e.Actor.ID)
		if e.Tool != "" {
			line += "  tool=" + e.Tool
		}
		if e.Outcome != "" {
			line += "  " + e.Outcome
		}
		if e.DurationMS > 0 {
			line += fmt.Sprintf("  %dms", e.DurationMS)
		}
		if e.Summary != "" {
			line += "  " + e.Summary
		}
		fmt.Fprintln(out, line)
	}
	return nil
}

var auditExportFlags auditFilterFlags
var auditExportFormat string
var auditExportOut string

var auditExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export audit events as JSON lines or CSV",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		filter, err := auditExportFlags.filter()
		if err != nil {
			return err
		}
		auditlog.RecordBestEffort(auditlog.Event{
			Type:    "audit.exported",
			Actor:   auditlog.Actor{ID: "local", Role: "operator", Source: "cli"},
			Scope:   filter.Scope,
			Outcome: auditExportFormat,
			Detail:  map[string]string{"type": filter.Type, "actor": filter.ActorID, "session": filter.SessionID},
		})
		w := cmd.OutOrStdout()
		if auditExportOut != "" {
			if dir := filepath.Dir(auditExportOut); dir != "." {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return err
				}
			}
			f, err := os.OpenFile(auditExportOut, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			w = f
		}
		n, err := auditlog.Export(w, filter, auditExportFormat)
		if err != nil {
			return err
		}
		if auditExportOut != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "exported %d audit events to %s\n", n, auditExportOut)
		}
		return nil
	},
}

var auditVerifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Verify the audit log hash chain and print its head",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		count, head, err := auditlog.Verify()
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "audit chain ok: %d events, head %s\n", count, head)
		fmt.Fprintln(cmd.OutOrStdout(), "copy the head hash somewhere else to detect a full rewrite later")
		return nil
	},
}

func init() {
	auditListFlags.add(auditListCmd)
	auditListFlags.add(auditCmd)
	addOutputFlags(auditListCmd, &auditListOutput)
	auditExportFlags.add(auditExportCmd)
	auditExportFlags.limit = 0
	auditExportCmd.Flags().StringVar(&auditExportFormat, "format", "jsonl", "export format: jsonl or csv")
	auditExportCmd.Flags().StringVar(&auditExportOut, "out", "", "write to this file (0600) instead of stdout")
	auditCmd.AddCommand(auditListCmd)
	auditCmd.AddCommand(auditExportCmd)
	auditCmd.AddCommand(auditVerifyCmd)
}
