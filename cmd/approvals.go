package cmd

// approvals.go is the operator's window into approval receipts: who
// requested a sensitive action, who approved or denied it, under what
// grant scope, and what the tool then did. Receipts fold from the
// hash-chained audit log, so this command reads the same record the
// Mini App API serves. It is an operator command; the agent-shell guard
// refuses it like audit, so a model cannot read the record of its own
// approvals.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"ceraa/internal/auditlog"
)

var approvalsCmd = &cobra.Command{
	Use:   "approvals",
	Short: "List and show approval records",
	Long: "Every time Ceraa asks before doing something sensitive,\n" +
		"a record is kept: who asked, what it wanted to do, who said\n" +
		"yes or no, when, whether it was approved once or from then on,\n" +
		"and what happened next. Denied and timed-out requests are\n" +
		"recorded too.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runApprovalsList(cmd)
	},
}

// plainApprovalStatus, plainGrantScope and plainApprovalScope keep
// raw stored values out of what the user reads. Stored values and
// the status filter keep their exact names.
func plainApprovalStatus(status string) string {
	switch status {
	case "pending":
		return "waiting for an answer"
	case "approved_once":
		return "approved once"
	case "approved_always":
		return "approved from then on"
	case "denied":
		return "denied"
	case "expired":
		return "timed out"
	case "cancelled", "canceled":
		return "called off"
	default:
		return strings.ReplaceAll(status, "_", " ")
	}
}

func plainGrantScope(scope string) string {
	switch scope {
	case "none":
		return "nothing, it was not approved"
	case "", "once":
		return "just that once"
	case "always":
		return "from then on, for that person, chat and tool"
	default:
		return strings.ReplaceAll(scope, "_", " ")
	}
}

func plainApprovalScope(scope string) string {
	switch {
	case scope == "" || scope == "owner":
		return "just you"
	case strings.HasPrefix(scope, "telegram-group:"):
		return "Telegram group " + strings.TrimPrefix(scope, "telegram-group:")
	default:
		return scope
	}
}

type receiptFilterFlags struct {
	limit   int
	scope   string
	actor   string
	status  string
	session string
}

func (f *receiptFilterFlags) add(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.limit, "limit", 50, "most recent records (0 for all)")
	cmd.Flags().StringVar(&f.scope, "scope", "", "only this place (owner, or telegram-group:<id>)")
	cmd.Flags().StringVar(&f.actor, "actor", "", "only requests from this id")
	cmd.Flags().StringVar(&f.status, "status", "", "only this outcome (pending, approved_once, approved_always, denied, expired, cancelled)")
	cmd.Flags().StringVar(&f.session, "session", "", "only this chat id")
}

func (f *receiptFilterFlags) filter() auditlog.ReceiptFilter {
	return auditlog.ReceiptFilter{
		Limit: f.limit, Scope: f.scope, ActorID: f.actor,
		Status: f.status, SessionID: f.session,
	}
}

var approvalsListFlags receiptFilterFlags
var approvalsListOutput outputFlags

var approvalsListCmd = &cobra.Command{
	Use:   "list",
	Short: "Show recent approval records",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runApprovalsList(cmd)
	},
}

func runApprovalsList(cmd *cobra.Command) error {
	receipts, err := auditlog.ListReceipts(approvalsListFlags.filter())
	if err != nil {
		return err
	}
	if approvalsListOutput.json {
		if receipts == nil {
			receipts = []auditlog.Receipt{}
		}
		return writeJSON(cmd.OutOrStdout(), receipts)
	}
	out := cmd.OutOrStdout()
	if len(receipts) == 0 {
		fmt.Fprintln(out, "No approval records yet.")
		return nil
	}
	for _, r := range receipts {
		line := fmt.Sprintf("%s  %s  %s, asked by %s, wanted to use %s",
			r.ShortCode, r.RequestedAt.Local().Format("2 Jan 15:04"),
			plainApprovalStatus(r.Status), r.Requester.Role, r.Tool)
		if r.Decider.ID != "" {
			line += ", decided by " + r.Decider.ID
		}
		if r.ToolOutcome != "" {
			line += ", then " + strings.ReplaceAll(r.ToolOutcome, "_", " ")
		}
		if r.ArgsPreview != "" {
			line += "  " + r.ArgsPreview
		}
		fmt.Fprintln(out, line)
	}
	return nil
}

var approvalsShowScope string
var approvalsShowOutput outputFlags

var approvalsShowCmd = &cobra.Command{
	Use:   "show <record-id-or-short-code>",
	Short: "Show one approval record in full",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		receipt, err := auditlog.GetReceipt(args[0], approvalsShowScope)
		if err != nil {
			return err
		}
		if approvalsShowOutput.json {
			return writeJSON(cmd.OutOrStdout(), receipt)
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Approval record %s (%s)\n", receipt.ID, receipt.ShortCode)
		fmt.Fprintf(out, "outcome: %s\n", plainApprovalStatus(receipt.Status))
		fmt.Fprintf(out, "asked %s by %s/%s via %s\n",
			receipt.RequestedAt.Local().Format("Mon 2 Jan 2006, 15:04"),
			receipt.Requester.Role, receipt.Requester.ID, receipt.Requester.Source)
		if !receipt.ExpiresAt.IsZero() {
			fmt.Fprintf(out, "runs out %s\n", receipt.ExpiresAt.Local().Format("Mon 2 Jan 2006, 15:04"))
		}
		if !receipt.DecidedAt.IsZero() {
			fmt.Fprintf(out, "decided %s by %s/%s via %s (%s)\n",
				receipt.DecidedAt.Local().Format("Mon 2 Jan 2006, 15:04"),
				receipt.Decider.Role, receipt.Decider.ID, receipt.Decider.Source, receipt.Decision)
		}
		fmt.Fprintf(out, "wanted to use: %s\n", receipt.Tool)
		if receipt.ArgsPreview != "" {
			fmt.Fprintf(out, "details: %s\n", receipt.ArgsPreview)
		}
		fmt.Fprintf(out, "fingerprint of those details: %s\n", receipt.ArgsHash)
		fmt.Fprintf(out, "approved: %s\n", plainGrantScope(receipt.GrantScope))
		fmt.Fprintf(out, "where: %s, chat %s", plainApprovalScope(receipt.Scope), receipt.ChatID)
		if receipt.RunID != "" {
			fmt.Fprintf(out, ", reply %s", receipt.RunID)
		}
		fmt.Fprintln(out)
		if receipt.ToolOutcome != "" {
			fmt.Fprintf(out, "what happened: %s", strings.ReplaceAll(receipt.ToolOutcome, "_", " "))
			if !receipt.ToolCompletedAt.IsZero() {
				fmt.Fprintf(out, " at %s", receipt.ToolCompletedAt.Local().Format("Mon 2 Jan 2006, 15:04"))
			}
			if receipt.DurationMS > 0 {
				fmt.Fprintf(out, " (%dms)", receipt.DurationMS)
			}
			fmt.Fprintln(out)
		}
		if receipt.Error != "" {
			fmt.Fprintf(out, "problem: %s\n", receipt.Error)
		}
		if len(receipt.AuditSeqs) > 0 {
			seqs := make([]string, len(receipt.AuditSeqs))
			for i, seq := range receipt.AuditSeqs {
				seqs[i] = fmt.Sprint(seq)
			}
			fmt.Fprintf(out, "history entries %s, latest fingerprint %s\n", strings.Join(seqs, ", "), receipt.ChainHead)
		}
		return nil
	},
}

var approvalsExportFlags receiptFilterFlags
var approvalsExportFormat string
var approvalsExportOut string

var approvalsExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export approval records as JSON lines or CSV",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		filter := approvalsExportFlags.filter()
		auditlog.RecordBestEffort(auditlog.Event{
			Type:    "approval.exported",
			Actor:   auditlog.Actor{ID: "local", Role: "operator", Source: "cli"},
			Scope:   filter.Scope,
			Outcome: approvalsExportFormat,
			Detail: map[string]string{
				"actor": filter.ActorID, "status": filter.Status, "session": filter.SessionID,
			},
		})
		w := cmd.OutOrStdout()
		if approvalsExportOut != "" {
			if dir := filepath.Dir(approvalsExportOut); dir != "." {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return err
				}
			}
			f, err := os.OpenFile(approvalsExportOut, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			w = f
		}
		n, err := auditlog.ExportReceipts(w, filter, approvalsExportFormat)
		if err != nil {
			return err
		}
		if approvalsExportOut != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Exported %d approval records to %s\n", n, approvalsExportOut)
		}
		return nil
	},
}

func init() {
	approvalsListFlags.add(approvalsListCmd)
	approvalsListFlags.add(approvalsCmd)
	addOutputFlags(approvalsListCmd, &approvalsListOutput)
	approvalsShowCmd.Flags().StringVar(&approvalsShowScope, "scope", "", "only this place (owner, or telegram-group:<id>)")
	addOutputFlags(approvalsShowCmd, &approvalsShowOutput)
	approvalsExportFlags.add(approvalsExportCmd)
	approvalsExportFlags.limit = 0
	approvalsExportCmd.Flags().StringVar(&approvalsExportFormat, "format", "jsonl", "export format: jsonl or csv")
	approvalsExportCmd.Flags().StringVar(&approvalsExportOut, "out", "", "write to this file instead of printing (only you can read it)")
	approvalsCmd.AddCommand(approvalsListCmd)
	approvalsCmd.AddCommand(approvalsShowCmd)
	approvalsCmd.AddCommand(approvalsExportCmd)
}
