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
)

var secretCmd = &cobra.Command{
	Use:   "secret",
	Short: "Store secrets in the encrypted store and migrate them out of config.json",
}

var secretPutCmd = &cobra.Command{
	Use:   "put <name>",
	Short: "Store a secret value read from stdin",
	Long:  "Store a secret under a name config fields can reference as $faze:<name>.\nThe value is read from stdin (a pipe or an interactive line, trailing\nnewline trimmed), so it never has to sit in a shell's argument list.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("open secret store: %w", err)
		}
		name := strings.TrimSpace(args[0])
		if name == "" {
			return fmt.Errorf("secret name is required")
		}
		if strings.HasPrefix(name, "sec/") || strings.ContainsAny(name, "\x00/") {
			return fmt.Errorf("secret names are plain labels, no separators: %q", name)
		}
		raw, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return fmt.Errorf("read secret from stdin: %w", err)
		}
		value := strings.TrimRight(string(raw), "\r\n")
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("refusing to store an empty secret")
		}
		if err := secret.Set(name, value); err != nil {
			return fmt.Errorf("store secret: %w", err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "stored %s (reference: %s)\n", name, config.SecretRef(name))
		return nil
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
			return fmt.Errorf("open secret store: %w", err)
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

var secretDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a stored secret",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("open secret store: %w", err)
		}
		name := strings.TrimSpace(args[0])
		if name == "" {
			return fmt.Errorf("secret name is required")
		}
		if err := secret.Delete(name); err != nil {
			return fmt.Errorf("delete secret: %w", err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "deleted %s\n", name)
		return nil
	},
}

var secretMigrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Move plaintext secrets from config.json into the encrypted store",
	Long:  "Read config.json, store every plaintext secret in the faze database under a\nstable name, replace the field with its $faze reference and save. The old\nfile is kept beside the new one as config.json.pre-secrets. Idempotent: a\nfield already in reference form is skipped. Restart the service afterwards,\nbecause a running daemon holds the plaintext it loaded at boot.",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := secret.Ensure(); err != nil {
			return fmt.Errorf("open secret store: %w", err)
		}
		cfg, err := config.LoadPersisted()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}

		type pending struct {
			name  string
			value string
			apply func(ref string)
		}
		var moved []pending
		add := func(name, value string, apply func(ref string)) {
			if v := strings.TrimSpace(value); v != "" && !config.IsSecretRef(v) {
				moved = append(moved, pending{name, value, apply})
			}
		}
		add("llm.api_key", cfg.LLM.APIKey, func(ref string) { cfg.LLM.APIKey = ref })
		ids := make([]string, 0, len(cfg.ProviderProfiles))
		for id := range cfg.ProviderProfiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			id := id
			add(fmt.Sprintf("profile.%s.api_key", id), cfg.ProviderProfiles[id].APIKey, func(ref string) {
				profile := cfg.ProviderProfiles[id]
				profile.APIKey = ref
				cfg.ProviderProfiles[id] = profile
			})
		}
		add("telegram.bot_token", cfg.Telegram.BotToken, func(ref string) { cfg.Telegram.BotToken = ref })

		if len(moved) == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "nothing to migrate: config.json holds no plaintext secrets")
			return nil
		}

		for _, item := range moved {
			if err := secret.Set(item.name, item.value); err != nil {
				return fmt.Errorf("store %s: %w", item.name, err)
			}
		}

		// Back up the old file before the fields are rewritten, so the
		// plaintext survives the migration on disk exactly once more.
		configPath := filepath.Join(paths.DataDir(), "config.json")
		raw, err := os.ReadFile(configPath)
		if err != nil {
			return fmt.Errorf("read %s for backup: %w", configPath, err)
		}
		backupPath := configPath + ".pre-secrets"
		if err := os.WriteFile(backupPath, raw, 0o600); err != nil {
			return fmt.Errorf("write backup %s: %w", backupPath, err)
		}

		// The stored secrets are durable first; only then do the file's fields
		// flip to references, so a failed store never leaves a reference that
		// resolves to nothing.
		for _, item := range moved {
			item.apply(config.SecretRef(item.name))
		}

		if err := config.Save(cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
		for _, item := range moved {
			fmt.Fprintf(cmd.OutOrStdout(), "moved %s -> %s\n", item.name, config.SecretRef(item.name))
		}
		fmt.Fprintf(cmd.OutOrStdout(), "config.json rewritten with references; the old file is %s\n", backupPath)
		fmt.Fprintln(cmd.OutOrStdout(), "restart the service so the daemon loads the reference form")
		return nil
	},
}

func init() {
	secretCmd.AddCommand(secretPutCmd)
	secretCmd.AddCommand(secretListCmd)
	secretCmd.AddCommand(secretMigrateCmd)
	secretCmd.AddCommand(secretDeleteCmd)
}
