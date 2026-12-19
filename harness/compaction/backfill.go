package compaction

import (
	"context"
	"time"

	"ceraa/internal/config"
)

// Backfill: the one-time, opt-in walk that makes old work matchable.
// It rebuilds each memory index so discarded extracts use the current
// 16 KB cap instead of the old 4 KB one, and harvests the Memory
// Harvest bullets stored compaction summaries already carry into the
// claim store. No model runs and no transcript is re-read for facts:
// the session authored those bullets when it folded, and dedupe makes
// a second run a no-op. Dry-run reports what it would touch and
// changes nothing.

// BackfillOptions controls one backfill pass. ClaimsFile empty
// resolves the configured claim log.
type BackfillOptions struct {
	DryRun     bool
	ClaimsFile string
}

// BackfillReport is the estimate and the outcome in one shape, so a
// dry-run prints exactly what a real run would attempt.
type BackfillReport struct {
	DryRun          bool
	Sessions        int
	MemorySessions  int
	ExtractsRebuilt int
	HarvestBullets  int
	ClaimsWritten   int
}

func Backfill(ctx context.Context, dir string, opts BackfillOptions) (BackfillReport, error) {
	report := BackfillReport{DryRun: opts.DryRun}
	claimsPath := opts.ClaimsFile
	if claimsPath == "" {
		claimsPath = config.ClaimsFile()
	}

	// Session privacy stamps for legacy entries that carry none.
	store := storeForDir(dir)
	scopeOf := func(id string) string {
		if store == nil {
			return config.PrivacyOwner
		}
		if sess, err := store.Load(id); err == nil && sess.Scope != "" {
			return sess.Scope
		}
		return config.PrivacyOwner
	}

	if ids, err := memoryDocIDs(dir); err == nil {
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return report, err
			}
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
			for _, entry := range af.Entries {
				report.HarvestBullets += len(parseMemoryHarvest(entry.Memory))
				if opts.DryRun {
					continue
				}
				privacy := entry.Privacy
				if privacy == "" {
					privacy = scopeOf(id)
				}
				written, err := HarvestMemoryClaims(claimsPath, id, privacy, entry.Memory)
				if err != nil {
					return report, err
				}
				report.ClaimsWritten += written
			}
		}
	}

	if store != nil {
		if ids, err := store.ListTopLevel(); err == nil {
			report.Sessions = len(ids)
		}
	}
	return report, nil
}
