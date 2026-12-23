package cmd

// secret.go manages Ceraa's secret material in the encrypted secret store
// (internal/secret): config fields carry "$secret:<name>" references, the
// values live AES-256-GCM encrypted under the store's own key file, and this
// is where an operator moves the plaintext out of config.json once.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"ceraa/internal/config"
	"ceraa/internal/paths"
	"ceraa/internal/secret"
	"ceraa/internal/undo"
)

var secretCmd = &cobra.Command{
	Use:     "secret",
	Aliases: []string{"sec"},
	Short:   "Store secrets in the encrypted store and migrate them out of config.json",
}

var secretPutOutput outputFlags

var secretPutCmd = &cobra.Command{
	Use:   "put <name>",
	Short: "Store a secret value read from stdin",
	Long:  "Store a secret under a name config fields can reference as $faze:<name>.\nThe value is read from stdin (a pipe or an interactive line, trailing\nnewline trimmed), so it never has to sit in a shell's argument list.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("I could not open where secrets are kept, so that did not happen. Try again in a moment. Details: %w", err)
		}
		name := strings.TrimSpace(args[0])
		if name == "" {
			return fmt.Errorf("Name the secret first, for example: ceraa secret put api_key")
		}
		if strings.HasPrefix(name, "sec/") || strings.ContainsAny(name, "\x00/") {
			return fmt.Errorf("That secret name does not work: %q. Use a plain label like api_key, with no separators.", name)
		}
		raw, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return fmt.Errorf("I could not read that secret, so nothing was stored. Send it again. Details: %w", err)
		}
		value := strings.TrimRight(string(raw), "\r\n")
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("That secret was empty, so nothing was stored. Send the value and try again.")
		}
		if _, err := undo.Take(paths.DataDir(), "secret put "+name, filepath.Join(paths.DataDir(), "secrets.json")); err != nil {
			return err
		}
		if err := secret.Set(name, value); err != nil {
			return fmt.Errorf("I could not store that secret, so nothing changed. Try again in a moment. Details: %w", err)
		}
		return emitResult(cmd, &secretPutOutput, fmt.Sprintf("stored %s (reference: %s)", name, config.SecretRef(name)), secretListRow{Name: name, Reference: config.SecretRef(name)})
	},
}

// secretListRow is one entry in `secret list --json`.
type secretListRow struct {
	Name      string `json:"name"`
	Reference string `json:"reference"`
}

var secretListOutput outputFlags

var secretListCmd = &cobra.Command{
	Use:   "list",
	Short: "List stored secret names",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("I could not open where secrets are kept, so that did not happen. Try again in a moment. Details: %w", err)
		}
		out := cmd.OutOrStdout()
		names := secret.List()
		if secretListOutput.json {
			rows := make([]secretListRow, 0, len(names))
			for _, name := range names {
				rows = append(rows, secretListRow{Name: name, Reference: config.SecretRef(name)})
			}
			return writeJSON(out, rows)
		}
		if secretListOutput.verbose {
			fmt.Fprintf(out, "Store: %s\n", filepath.Join(paths.DataDir(), "secrets.json"))
		}
		if len(names) == 0 {
			if !secretListOutput.quiet {
				fmt.Fprintln(out, "no secrets stored")
			}
			return nil
		}
		for _, name := range names {
			if secretListOutput.quiet {
				fmt.Fprintln(out, name)
				continue
			}
			fmt.Fprintf(out, "%s (%s)\n", name, config.SecretRef(name))
		}
		return nil
	},
}

var secretDeleteMutation mutationFlags
var secretDeleteOutput outputFlags

var secretDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a stored secret",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("I could not open where secrets are kept, so that did not happen. Try again in a moment. Details: %w", err)
		}
		name := strings.TrimSpace(args[0])
		if name == "" {
			return fmt.Errorf("Name the secret first, for example: ceraa secret put api_key")
		}
		if err := secretDeleteMutation.confirm(cmd, fmt.Sprintf("delete secret %q", name)); err != nil {
			return err
		}
		if secretDeleteMutation.dryRun {
			fmt.Fprintf(cmd.OutOrStdout(), "would delete %s\n", name)
			return nil
		}
		if _, err := undo.Take(paths.DataDir(), "secret delete "+name, filepath.Join(paths.DataDir(), "secrets.json")); err != nil {
			return err
		}
		if err := secret.Delete(name); err != nil {
			return fmt.Errorf("I could not delete that secret, so it is still stored. Try again in a moment. Details: %w", err)
		}
		return emitResult(cmd, &secretDeleteOutput, "deleted "+name, struct {
			Deleted string `json:"deleted"`
		}{name})
	},
}

var secretMigrateMutation mutationFlags

var secretMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Move plaintext secrets from config.json into the encrypted store",
	Long:  "Read config.json, store every plaintext secret in the faze database under a\nstable name, replace the field with its $faze reference and save. The\nplaintext copies taken along the way (the undo snapshot and any\nconfig.json.pre-secrets left by an older build) are scrubbed once the\nmove verifies. Idempotent: a field already in reference form is\nskipped. Restart the service afterwards, because a running daemon\nholds the plaintext it loaded at boot.",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("I could not open where secrets are kept, so that did not happen. Try again in a moment. Details: %w", err)
		}
		cfg, err := config.LoadPersisted()
		if err != nil {
			return fmt.Errorf("I could not read your settings, so nothing was moved. Check the settings file, then try again. Details: %w", err)
		}

		type pending struct {
			name  string
			value string
			apply func(cfg *config.Config, ref string)
		}
		var moved []pending
		add := func(name, value string, apply func(cfg *config.Config, ref string)) {
			if v := strings.TrimSpace(value); v != "" && !config.IsSecretRef(v) {
				moved = append(moved, pending{name, value, apply})
			}
		}
		add("llm.api_key", cfg.LLM.APIKey, func(cfg *config.Config, ref string) { cfg.LLM.APIKey = ref })
		ids := make([]string, 0, len(cfg.ProviderProfiles))
		for id := range cfg.ProviderProfiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			id := id
			add(fmt.Sprintf("profile.%s.api_key", id), cfg.ProviderProfiles[id].APIKey, func(cfg *config.Config, ref string) {
				profile := cfg.ProviderProfiles[id]
				profile.APIKey = ref
				cfg.ProviderProfiles[id] = profile
			})
		}
		add("telegram.bot_token", cfg.Telegram.BotToken, func(cfg *config.Config, ref string) { cfg.Telegram.BotToken = ref })

		if len(moved) == 0 {
			// A pre-secrets backup from an older build is stale
			// plaintext beside a config that no longer needs it.
			_ = os.Remove(filepath.Join(paths.DataDir(), "config.json.pre-secrets"))
			fmt.Fprintln(cmd.OutOrStdout(), "nothing to migrate: config.json holds no plaintext secrets")
			return nil
		}

		if err := secretMigrateMutation.confirm(cmd, "move plaintext secrets into the encrypted store"); err != nil {
			return err
		}
		if secretMigrateMutation.dryRun {
			for _, item := range moved {
				fmt.Fprintf(cmd.OutOrStdout(), "would move %s -> %s\n", item.name, config.SecretRef(item.name))
			}
			return nil
		}

		configPath := filepath.Join(paths.DataDir(), "config.json")
		undoID, err := undo.Take(paths.DataDir(), "secret migrate", configPath, filepath.Join(paths.DataDir(), "secrets.json"))
		if err != nil {
			return err
		}
		for _, item := range moved {
			if err := secret.Set(item.name, item.value); err != nil {
				return fmt.Errorf("I could not store %s, so the move stopped. Try again in a moment. Details: %w", item.name, err)
			}
			// Verify the stored value reads back before the plaintext
			// field is replaced: a reference that resolves to nothing
			// is worse than the plaintext it replaced.
			if got, gerr := secret.Get(item.name); gerr != nil || got != item.value {
				return fmt.Errorf("I stored %s but could not read it back, so your settings were not changed. Try again in a moment. Details: %v", item.name, gerr)
			}
		}

		// The stored secrets are durable first; only then do the file's fields
		// flip to references, so a failed store never leaves a reference that
		// resolves to nothing. The flip runs through Store.Update against
		// the stored document, so a concurrent daemon edit is not
		// overwritten by this process's earlier load.
		if err := config.NewStore().Update(func(stored *config.Config) error {
			for _, item := range moved {
				item.apply(stored, config.SecretRef(item.name))
			}
			return nil
		}); err != nil {
			return fmt.Errorf("I could not save your settings, so the move did not finish. Try again in a moment. Details: %w", err)
		}
		// Scrub the plaintext copies: the undo snapshot holds the old
		// config whole, and older builds left config.json.pre-secrets
		// beside it indefinitely. Both defeat the migration if kept.
		_ = undo.Delete(paths.DataDir(), undoID)
		_ = os.Remove(configPath + ".pre-secrets")
		for _, item := range moved {
			fmt.Fprintf(cmd.OutOrStdout(), "moved %s -> %s\n", item.name, config.SecretRef(item.name))
		}
		fmt.Fprintln(cmd.OutOrStdout(), "config.json rewritten with references; plaintext copies scrubbed")
		fmt.Fprintln(cmd.OutOrStdout(), "restart the service so the daemon loads the reference form")
		return nil
	},
}

func init() {
	secretCmd.AddCommand(secretPutCmd)
	secretCmd.AddCommand(secretListCmd)
	secretCmd.AddCommand(secretMigrateCmd)
	secretCmd.AddCommand(secretDeleteCmd)
	addOutputFlags(secretListCmd, &secretListOutput)
	addOutputFlags(secretPutCmd, &secretPutOutput)
	addOutputFlags(secretDeleteCmd, &secretDeleteOutput)
	secretDeleteMutation.add(secretDeleteCmd)
	secretMigrateMutation.add(secretMigrateCmd)
}
