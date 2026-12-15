package compaction

import (
	"context"
	"time"
)

// Backfill: the one-time, opt-in walk that makes old work matchable.
// It rebuilds each memory index so discarded extracts use the current
// 16 KB cap instead of the old 4 KB one, then extracts claims from every
// session delta the watermark has not covered. Watermarks stamp as it
// goes, so an interrupted run resumes where it stopped and a second run
// is a no-op. Dry-run reports the cost estimate and touches nothing.

// BackfillOptions controls one backfill pass. Extract may be nil, in
// which case indexes rebuild and deltas are reported but no model calls
// happen and no watermarks advance past signal-bearing deltas.
type BackfillOptions struct {
	DryRun   bool
	Extract  ClaimExtractor
	Settings ExtractSettings
}

// BackfillReport is the estimate and the outcome in one shape, so a
// dry-run prints exactly what a real run would attempt.
type BackfillReport struct {
	DryRun           bool
	Sessions         int
	MemorySessions   int
	ExtractsRebuilt  int
	Deltas           int
	EstimatedTokens  int
	ClaimsWritten    int
	SkippedBudget    int
	SkippedPrefilter int
}

func Backfill(ctx context.Context, dir string, opts BackfillOptions) (BackfillReport, error) {
	report := BackfillReport{DryRun: opts.DryRun}
	settings := opts.Settings.withDefaults()

	if ids, err := memoryDocIDs(dir); err == nil {
		for _, id := range ids {
			af, exists, err := ReadMemory(dir, id)
			if err != nil || !exists || len(af.Entries) == 0 {
				continue
			}
			report.MemorySessions++
			rebuilt := false
			for _, entry := range af.Entries {
				if len(discardedExtract(entry.Discarded)) > 4096 {
					rebuilt = true
					break
				}
			}
			if _, ok := readMemoryIndex(dir, id); !ok {
				rebuilt = true
			}
			if rebuilt {
				report.ExtractsRebuilt++
				if !opts.DryRun {
					backfillMemoryIndex(dir, id, af, time.Now())
				}
			}
		}
	}

	store := storeForDir(dir)
	if store == nil {
		return report, nil
	}
	ids, err := store.ListTopLevel()
	if err != nil {
		return report, err
	}
	for _, id := range ids {
		sess, err := store.Load(id)
		if err != nil || len(sess.Messages) == 0 {
			continue
		}
		report.Sessions++
		wm := loadExtractWatermark(dir, id)
		delta := deltaMessages(sess, wm)
		if len(delta) == 0 {
			continue
		}
		if !deltaHasSignal(delta) {
			report.SkippedPrefilter++
			if !opts.DryRun && settings.Enabled {
				// Stamp quiet sessions so the walk never re-reads them.
				_, _ = ExtractSessionDelta(ctx, dir, sess, nil, settings)
			}
			continue
		}
		report.Deltas++
		report.EstimatedTokens += EstimateExtractTokens(condenseDelta(delta))
		if opts.DryRun {
			continue
		}
		res, err := ExtractSessionDelta(ctx, dir, sess, opts.Extract, settings)
		if err != nil {
			return report, err
		}
		report.ClaimsWritten += res.ClaimsWritten
		if res.Skipped == "budget" {
			report.SkippedBudget++
		}
	}
	return report, nil
}
