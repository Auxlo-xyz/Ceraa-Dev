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
		return nil, 0, fmt.Errorf("I could not read your settings, so that did not happen. Check the settings file, then try again. Details: %w", err)
	}
	owner := cfg.Telegram.AllowedUserID
	return &contextpack.Service{Dir: contextpack.DefaultDir(), OwnerID: owner}, owner, nil
}

var contextPackCmd = &cobra.Command{
	Use:   "contextpack",
	Short: "Business details Ceraa can draw on: company, clients, products, tone",
	Long: `These hold your business details in sections: company,
clients, products, tone, and how things run. Only the sections that
match what you are talking about are brought in, and only where they
belong (just you, shared, or one Telegram group). Nothing sits in
every reply. A section that is still blank is never used, and match
tells you it is still blank.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runContextPackList(cmd)
	},
}

var contextPackListOutput outputFlags

var contextPackListCmd = &cobra.Command{
	Use:   "list",
	Short: "List your business details",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runContextPackList(cmd)
	},
}

func plainPackScope(scope string) string {
	switch {
	case scope == "" || scope == "owner":
		return "just you"
	case scope == "shared":
		return "everyone here"
	case strings.HasPrefix(scope, "telegram-group:"):
		return "Telegram group " + strings.TrimPrefix(scope, "telegram-group:")
	default:
		return scope
	}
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
		fmt.Fprintln(cmd.OutOrStdout(), "Nothing saved yet. Create one with: ceraa contextpack create acme --name \"Acme Studio\" --company \"...\" --tone \"...\"")
		return nil
	}
	for _, pack := range packs {
		missing := pack.Missing()
		fmt.Fprintf(cmd.OutOrStdout(), "%s (%s), for %s, %d sections, %d still blank\n",
			pack.Name, pack.ID, plainPackScope(pack.Scope), len(pack.Sections), len(missing))
	}
	return nil
}

var contextPackShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Show one set of business details and where it came from",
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
		fmt.Fprintf(out, "%s (%s), for %s, from %s, added by %s, updated %s\n",
			pack.ID, pack.Name, pack.Scope, pack.Source, pack.CreatedBy, pack.UpdatedAt.Format("2006-01-02"))
		for _, sec := range pack.Sections {
			state := ""
			if contextpack.CleanBody(sec.Body) == "" && strings.TrimSpace(sec.Body) != "" {
				state = " [still blank, not used]"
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
	Short: "Save a new set of business details",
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
		fmt.Fprintf(cmd.OutOrStdout(), "Saved %s for %s, with %d sections.\n", pack.ID, plainPackScope(pack.Scope), len(pack.Sections))
		return nil
	},
}

var contextPackSetSectionCmd = &cobra.Command{
	Use:   "set-section <id>",
	Short: "Add or replace one section",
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
		fmt.Fprintf(cmd.OutOrStdout(), "Updated %s. %d sections, %d still blank.\n", pack.ID, len(pack.Sections), len(pack.Missing()))
		return nil
	},
}

var contextPackDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a set of business details (needs --confirm)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !cpFlags.confirm {
			return fmt.Errorf("add --confirm if you really want to delete it")
		}
		svc, owner, err := contextPackService()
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

var contextPackMatchCmd = &cobra.Command{
	Use:   "match <query...>",
	Short: "See which sections a message would bring in",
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
			fmt.Fprintln(out, "No sections matched that.")
		} else {
			fmt.Fprintln(out, result.Block)
		}
		for _, missing := range result.Missing {
			fmt.Fprintf(out, "still blank: %s\n", missing)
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
	contextPackCreateCmd.Flags().StringVar(&cpFlags.name, "name", "", "name for these details")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.scope, "scope", "owner", "who it is for: owner, shared, or telegram-group:<id>")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.company, "company", "", "what to say about the company")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.clients, "clients", "", "what to say about clients")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.products, "products", "", "what to say about products")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.tone, "tone", "", "how it should sound")
	contextPackCreateCmd.Flags().StringVar(&cpFlags.operations, "operations", "", "how things run day to day")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.sectionKind, "kind", "custom", "company, clients, products, tone, operations, custom")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.sectionTitle, "title", "", "section heading")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.body, "body", "", "what the section says")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.keywords, "keywords", "", "words that bring this section in, separated by commas")
	contextPackSetSectionCmd.Flags().StringVar(&cpFlags.entities, "entities", "", "exact names that bring this section in, separated by commas")
	contextPackDeleteCmd.Flags().BoolVar(&cpFlags.confirm, "confirm", false, "yes, delete it")
	contextPackMatchCmd.Flags().StringVar(&cpFlags.matchScope, "scope", "owner", "match as if talking in: owner, shared, or telegram-group:<id>")
	contextPackMatchCmd.Flags().IntVar(&cpFlags.matchCap, "cap", contextpack.DefaultMatchCap, "most characters to bring in")
	contextPackCmd.AddCommand(contextPackListCmd, contextPackShowCmd, contextPackCreateCmd,
		contextPackSetSectionCmd, contextPackDeleteCmd, contextPackMatchCmd)
}
