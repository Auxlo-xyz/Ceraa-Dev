package cmd

import (
	"context"
	"fmt"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/llm"
	"ceraa/internal"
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
	Short: "Index old sessions and extract claims from uncovered deltas",
	Long: `One-time, opt-in walk over stored sessions and compaction memories.
Rebuilds memory indexes at the current 16 KB discarded-extract cap and
extracts typed claims from session deltas the extraction watermark has
not covered, under the daily extraction token budgets
(CERAA_MEMORY_EXTRACT_DAILY_TOKENS, CERAA_MEMORY_EXTRACT_SESSION_TOKENS;
CERAA_MEMORY_EXTRACT=off disables extraction). Extraction rides the
lightweight note-learner model configuration (CERAA_NOTE_LEARNER_* or
CERAA_PROPOSER_*), never the main model by default. Watermarks stamp as
it goes, so an interrupted run resumes and a second run is a no-op.
Run it while the bot is stopped: the store is single-writer.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		main := llm.FromProvider(cfg.LLM.URL, cfg.LLM.APIKey, cfg.LLM.Model)
		extract, hasExtractor := internal.MemoryExtractor(main)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		report, err := compaction.Backfill(ctx, cfg.SessionFile, compaction.BackfillOptions{
			DryRun:   memoryBackfillDryRun,
			Extract:  extract,
			Settings: compaction.ExtractSettingsFromEnv(),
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
		fmt.Fprintf(out, "deltas with signal: %d, estimated extraction tokens: %d, quiet sessions skipped: %d\n",
			report.Deltas, report.EstimatedTokens, report.SkippedPrefilter)
		if !report.DryRun {
			fmt.Fprintf(out, "claims written: %d, deltas paused by budget: %d\n",
				report.ClaimsWritten, report.SkippedBudget)
			if !hasExtractor && report.Deltas > 0 {
				fmt.Fprintln(out, "no lightweight extractor configured (CERAA_NOTE_LEARNER_* or CERAA_PROPOSER_*): indexes rebuilt, claims not extracted, watermarks left for a later run")
			}
		}
		return nil
	},
}

func init() {
	memoryBackfillCmd.Flags().BoolVar(&memoryBackfillDryRun, "dry-run", false, "report the estimate and change nothing")
	memoryCmd.AddCommand(memoryBackfillCmd)
}
