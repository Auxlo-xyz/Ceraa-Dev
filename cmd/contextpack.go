package cmd

// contextpack.go is the operator surface for business context packs:
// structured company, clients, products, tone, and operations sections
// that load only when a turn matches them, under a character cap, in
// their privacy scope. It is an operator command; the agent-shell
// guard refuses it like agents and secret.

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"ceraa/internal/config"
	"ceraa/internal/contextpack"
)

func contextPackService() (*contextpack.Service, int64, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, 0, fmt.Errorf("load config: %w", err)
	}
	owner := cfg.Telegram.AllowedUserID
	return &contextpack.Service{Dir: contextpack.DefaultDir(), OwnerID: owner}, owner, nil
}

var contextPackCmd = &cobra.Command{
	Use:   "contextpack",
	Short: "Business context packs: company, clients, products, tone",
	Long: `Context packs hold structured business context as typed sections.
Only sections matching the current turn load, under a hard cap, in
the pack's scope (owner, shared, or telegram-group:<id>). Nothing is
standing context. TODO placeholder sections never inject; match
reports them as missing. Onboarding seeds land here to be filled.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runContextPackList(cmd)
	},
}

var contextPackListOutput outputFlags

var contextPackListCmd = &cobra.Command{
	Use:   "list",
	Short: "List context packs",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runContextPackList(cmd)
	},
}

func runContextPackList(cmd *cobra.Command) error {
	svc, owner, err := contextPackService()
	if err != nil {
		return err
	}
	packs, err := svc.List(owner)
	if err != nil {
		return err
	}
	if contextPackListOutput.json {
		return writeJSON(cmd.OutOrStdout(), packs)
	}
	if len(packs) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no context packs yet; create one with: ceraa contextpack create acme --name \"Acme Studio\" --company \"...\" --tone \"...\"")
		return nil
	}
	for _, pack := range packs {
		missing := pack.Missing()
		fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  scope=%s sections=%d missing=%d\n",
			pack.ID, pack.Name, pack.Scope, len(pack.Sections), len(missing))
	}
	return nil
}

var contextPackShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Show one context pack with provenance",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := contextPackService()
		if err != nil {
			return err
		}
		pack, err := svc.Get(owner, args[0])
		if err != nil {
			return err
		}
		if contextPackListOutput.json {
			return writeJSON(cmd.OutOrStdout(), pack)
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "%s  %s  scope=%s source=%s created_by=%s updated=%s\n",
			pack.ID, pack.Name, pack.Scope, pack.Source, pack.CreatedBy, pack.UpdatedAt.Format("2006-01-02"))
		for _, sec := range pack.Sections {
			state := ""
			if contextpack.CleanBody(sec.Body) == "" && strings.TrimSpace(sec.Body) != "" {
				state = " [placeholder, not injected]"
			}
			fmt.Fprintf(out, "\n[%s] %s%s\n%s\n", sec.Kind, sec.Title, state, sec.Body)
		}
		if len(pack.History) > 0 {
			fmt.Fprintln(out, "\nhistory:")
			for _, h := range pack.History {
				fmt.Fprintf(out, "  %s %s by %s %s\n", h.At.Format("2006-01-02"), h.Action, h.Actor, h.Detail)
			}
		}
		return nil
	},
}

type contextPackFlags struct {
	name, scope                      string
	company, clients, products, tone string
	operations                       string
	confirm                          bool
	sectionKind, sectionTitle, body  string
	keywords, entities               string
	matchScope                       string
	matchCap                         int
}

var cpFlags contextPackFlags

func (f *contextPackFlags) sections() []contextpack.Section {
	var out []contextpack.Section
	for _, item := range []struct{ kind, title, body string }{
		{contextpack.KindCompany, "Company", f.company},
		{contextpack.KindClients, "Clients", f.clients},
		{contextpack.KindProducts, "Products", f.products},
		{contextpack.KindTone, "Tone", f.tone},
		{contextpack.KindOperations, "Operations", f.operations},
	} {
		if strings.TrimSpace(item.body) != "" {
			out = append(out, contextpack.Section{Kind: item.kind, Title: item.title, Body: item.body})
		}
	}
	return out
}

var contextPackCreateCmd = &cobra.Command{
	Use:   "create <id>",
	Short: "Create a context pack",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := contextPackService()
		if err != nil {
			return err
		}
		pack, err := svc.Create(owner, contextpack.Input{
			ID: args[0], Name: cpFlags.name, Scope: cpFlags.scope,
			Sections: cpFlags.sections(),
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "created %s scope=%s sections=%d\n", pack.ID, pack.Scope, len(pack.Sections))
		return nil
	},
}

var contextPackSetSectionCmd = &cobra.Command{
	Use:   "set-section <id>",
	Short: "Add or replace one section (fills onboarding TODOs)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, owner, err := contextPackService()
		if err != nil {
			return err
		}
		pack, err := svc.SetSection(owner, args[0], contextpack.Section{
			Kind: cpFlags.sectionKind, Title: cpFlags.sectionTitle, Body: cpFlags.body,
			Keywords: splitCSV(cpFlags.keywords), Entities: splitCSV(cpFlags.entities),
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "updated %s sections=%d missing=%d\n", pack.ID, len(pack.Sections), len(pack.Missing()))
		return nil
	},
}

var contextPackDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a context pack (needs --confirm)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !cpFlags.confirm {
			return fmt.Errorf("delete requires --confirm")
		}
		svc, owner, err := contextPackService()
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

var contextPackMatchCmd = &cobra.Command{
	Use:   "match <query...>",
	Short: "Preview matched loading for a query in a scope",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, _, err := contextPackService()
		if err != nil {
			return err
		}
		result := svc.Match(strings.Join(args, " "), cpFlags.matchScope, cpFlags.matchCap)
		if contextPackListOutput.json {
			return writeJSON(cmd.OutOrStdout(), result)
		}
		out := cmd.OutOrStdout()
		if result.Block == "" {
			fmt.Fprintln(out, "no sections matched")
		} else {
			fmt.Fprintln(out, result.Block)
		}
		for _, missing := range result.Missing {
			fmt.Fprintf(out, "missing placeholder: %s\n", missing)
		}
		return nil
	},
}

func splitCSV(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func init() {
	contextPackCreateCmd.Flags().StringVar(&cpFlags.name, "name", "", "pack name")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.scope, "scope", "owner", "owner, shared, or telegram-group:<id>")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.company, "company", "", "company section body")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.clients, "clients", "", "clients section body")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.products, "products", "", "products section body")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.tone, "tone", "", "tone section body")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.operations, "operations", "", "operations section body")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.sectionKind, "kind", "custom", "company, clients, products, tone, operations, custom")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.sectionTitle, "title", "", "section title")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.body, "body", "", "section body")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.keywords, "keywords", "", "comma-separated matching keywords")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.entities, "entities", "", "comma-separated exact names")
	contextPackDeleteCmd.Flags().BoolVar(&cpFlags.confirm, "confirm", false, "confirm deletion")
	contextPackMatchCmd.Flags().StringVar(&cpFlags.matchScope, "scope", "owner", "run scope to match as")
	contextPackMatchCmd.Flags().IntVar(&cpFlags.matchCap, "cap", contextpack.DefaultMatchCap, "character cap for the block")
	contextPackCmd.AddCommand(contextPackListCmd, contextPackShowCmd, contextPackCreateCmd,
		contextPackSetSectionCmd, contextPackDeleteCmd, contextPackMatchCmd)
}
