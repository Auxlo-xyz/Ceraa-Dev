package cmd

import (
	"fmt"

	"ceraa/harness/compaction"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"

	"github.com/spf13/cobra"
)

var memigrateCmd = &cobra.Command{
	Use:   "memigrate",
	Short: "Migrate stored records from the legacy summary key to memory",
	Long: `Rewrites stored data that still carries the "summary" JSON key under the
new "memory" name: session records (checkpoints and attempts ride inside
them), message-log records and archive documents.

The bot runs the same pass when it opens its store, so this is for a store
no process has booted since the rename, or for checking what a migration
moved. Run it while the bot is stopped: the store is single-writer.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		sessions, err := sessionstore.MigrateMemoryKeys()
		if err != nil {
			return fmt.Errorf("migrate session records: %w", err)
		}
		archives, err := compaction.MigrateArchiveMemoryKeys(cfg.SessionFile)
		if err != nil {
			return fmt.Errorf("migrate archive documents: %w", err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "rewrote %d session/message record(s), %d archive document(s)\n", sessions, archives)
		return nil
	},
}
