package cmd

import (
	"context"
	"fmt"
	"time"

	"ceraa/harness/compaction"
	"ceraa/internal/config"

	"github.com/spf13/cobra"
)

var memoryBackfillDryRun bool

var memoryCmd = &cobra.Command{
	Use:   "memory",
	Short: "Maintain cross-day memory: claims, matching, and backfill",
}

var memoryBackfillCmd = &cobra.Command{
	Use:   "backfill",
	Short: "Index old sessions and harvest stored compaction summaries",
	Long: `One-time, opt-in walk over stored compaction memories.
Rebuilds memory indexes at the current 16 KB discarded-extract cap and
harvests the worth-remembering bullets stored summaries already carry
into the claim store. No model runs: the session authored those
bullets when it folded, and dedupe makes a second run a no-op.
Run it while the bot is stopped: the store is single-writer.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		report, err := compaction.Backfill(ctx, cfg.SessionFile, compaction.BackfillOptions{
			DryRun: memoryBackfillDryRun,
		})
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		verb := "backfilled"
		if report.DryRun {
			verb = "dry run: would backfill"
		}
		fmt.Fprintf(out, "%s %d session(s), %d memory session(s), %d extract index rebuild(s)\n",
			verb, report.Sessions, report.MemorySessions, report.ExtractsRebuilt)
		fmt.Fprintf(out, "harvest bullets in stored summaries: %d\n", report.HarvestBullets)
		if !report.DryRun {
			fmt.Fprintf(out, "claims written: %d\n", report.ClaimsWritten)
		}
		return nil
	},
}

func init() {
	memoryBackfillCmd.Flags().BoolVar(&memoryBackfillDryRun, "dry-run", false, "report the estimate and change nothing")
	memoryCmd.AddCommand(memoryBackfillCmd)
}
