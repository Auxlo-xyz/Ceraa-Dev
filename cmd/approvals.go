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
	"time"

	"github.com/spf13/cobra"

	"ceraa/internal/auditlog"
)

var approvalsCmd = &cobra.Command{
	Use:   "approvals",
	Short: "List and show sensitive-action approval receipts",
	Long: "Every permission prompt mints a durable receipt in the audit log:\n" +
		"who requested the action, the redacted arguments and their hash,\n" +
		"who approved or denied it, when, the expiry, the grant scope\n" +
		"(once, or always for that actor, chat and tool), and the linked\n" +
		"tool outcome. Denied and expired requests have receipts too.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runApprovalsList(cmd)
	},
}

type receiptFilterFlags struct {
	limit   int
	scope   string
	actor   string
	status  string
	session string
}

func (f *receiptFilterFlags) add(cmd *cobra.Command) {
	cmd.Flags().IntVar(&f.limit, "limit", 50, "most recent receipts (0 for all)")
	cmd.Flags().StringVar(&f.scope, "scope", "", "only this scope (owner, telegram-group:<id>)")
	cmd.Flags().StringVar(&f.actor, "actor", "", "only this requester id")
	cmd.Flags().StringVar(&f.status, "status", "", "only this status (pending, approved_once, approved_always, denied, expired, cancelled)")
	cmd.Flags().StringVar(&f.session, "session", "", "only this session id")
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
	Short: "Show recent approval receipts",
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
		fmt.Fprintln(out, "no approval receipts recorded yet ("+auditlog.Path()+")")
		return nil
	}
	for _, r := range receipts {
		line := fmt.Sprintf("%s  %s  %s  %s/%s tool=%s",
			r.ShortCode, r.RequestedAt.UTC().Format("2006-01-02 15:04:05Z"),
			r.Status, r.Requester.Role, r.Requester.ID, r.Tool)
		if r.Decider.ID != "" {
			line += " decided_by=" + r.Decider.ID
		}
		if r.ToolOutcome != "" {
			line += " outcome=" + r.ToolOutcome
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
	Use:   "show <receipt-id-or-short-code>",
	Short: "Show one approval receipt in full",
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
		fmt.Fprintf(out, "receipt %s (%s)\n", receipt.ID, receipt.ShortCode)
		fmt.Fprintf(out, "status %s\n", receipt.Status)
		fmt.Fprintf(out, "requested %s by %s/%s via %s\n",
			receipt.RequestedAt.UTC().Format(time.RFC3339),
			receipt.Requester.Role, receipt.Requester.ID, receipt.Requester.Source)
		if !receipt.ExpiresAt.IsZero() {
			fmt.Fprintf(out, "expires %s\n", receipt.ExpiresAt.UTC().Format(time.RFC3339))
		}
		if !receipt.DecidedAt.IsZero() {
			fmt.Fprintf(out, "decided %s by %s/%s via %s (%s)\n",
				receipt.DecidedAt.UTC().Format(time.RFC3339),
				receipt.Decider.Role, receipt.Decider.ID, receipt.Decider.Source, receipt.Decision)
		}
		fmt.Fprintf(out, "action %s (perm_key %s)\n", receipt.Tool, receipt.PermKey)
		if receipt.ArgsPreview != "" {
			fmt.Fprintf(out, "args %s\n", receipt.ArgsPreview)
		}
		fmt.Fprintf(out, "args_hash %s\n", receipt.ArgsHash)
		fmt.Fprintf(out, "grant_scope %s\n", receipt.GrantScope)
		fmt.Fprintf(out, "scope %s chat %s session %s", receipt.Scope, receipt.ChatID, receipt.SessionID)
		if receipt.RunID != "" {
			fmt.Fprintf(out, " run %s", receipt.RunID)
		}
		fmt.Fprintln(out)
		if receipt.ToolOutcome != "" {
			fmt.Fprintf(out, "tool_outcome %s", receipt.ToolOutcome)
			if !receipt.ToolCompletedAt.IsZero() {
				fmt.Fprintf(out, " at %s", receipt.ToolCompletedAt.UTC().Format(time.RFC3339))
			}
			if receipt.DurationMS > 0 {
				fmt.Fprintf(out, " (%dms)", receipt.DurationMS)
			}
			fmt.Fprintln(out)
		}
		if receipt.Error != "" {
			fmt.Fprintf(out, "error %s\n", receipt.Error)
		}
		if len(receipt.AuditSeqs) > 0 {
			seqs := make([]string, len(receipt.AuditSeqs))
			for i, seq := range receipt.AuditSeqs {
				seqs[i] = fmt.Sprint(seq)
			}
			fmt.Fprintf(out, "audit_seqs %s chain_head %s\n", strings.Join(seqs, ","), receipt.ChainHead)
		}
		return nil
	},
}

var approvalsExportFlags receiptFilterFlags
var approvalsExportFormat string
var approvalsExportOut string

var approvalsExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export approval receipts as JSON lines or CSV",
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
			fmt.Fprintf(cmd.ErrOrStderr(), "exported %d approval receipts to %s\n", n, approvalsExportOut)
		}
		return nil
	},
}

func init() {
	approvalsListFlags.add(approvalsListCmd)
	approvalsListFlags.add(approvalsCmd)
	addOutputFlags(approvalsListCmd, &approvalsListOutput)
	approvalsShowCmd.Flags().StringVar(&approvalsShowScope, "scope", "", "only this scope (owner, telegram-group:<id>)")
	addOutputFlags(approvalsShowCmd, &approvalsShowOutput)
	approvalsExportFlags.add(approvalsExportCmd)
	approvalsExportFlags.limit = 0
	approvalsExportCmd.Flags().StringVar(&approvalsExportFormat, "format", "jsonl", "export format: jsonl or csv")
	approvalsExportCmd.Flags().StringVar(&approvalsExportOut, "out", "", "write to this file (0600) instead of stdout")
	approvalsCmd.AddCommand(approvalsListCmd)
	approvalsCmd.AddCommand(approvalsShowCmd)
	approvalsCmd.AddCommand(approvalsExportCmd)
}
