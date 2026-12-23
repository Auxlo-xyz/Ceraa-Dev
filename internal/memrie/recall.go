package memrie

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"ceraa/internal/logger"
)

// Recall and consolidation cutover. Ownership, by mode:
//
//   - off:    the old Markdown/JSONL stores serve and own
//     everything; the engine is never spawned.
//   - shadow: the old stores serve and solely own bond.md, the
//     detail index and the notes/pages tree. The engine is
//     consulted for recall comparison and may run its
//     consolidation, which writes only inside its own database
//     (see Client.Consolidate), so it cannot race the files.
//   - memrie: the engine serves recall search and owns bond,
//     index and pages through its database; old consolidation is
//     disabled so nothing rewrites bond.md or the pages under it.
//     The old files stay untouched as the rollback and as the
//     degradation fallback for reads.
//
// Hot-delta reconciliation stays coherent under that split
// because it is keyed to the pinned bond snapshot, not to
// consolidation: whichever engine rendered the snapshot, claims
// landing after the snapshot watermark ride the delta overlay
// (engine-served in memrie mode, old-served in shadow/off, old
// again on degradation), and the next snapshot epoch absorbs
// them and clears the shown set. Engine consolidation never
// moves the watermark and writes no files, so it cannot churn a
// pinned prefix or strand a delta claim between two owners.

// RecallSearch runs one recall-tool search under the mode flag.
// old is the old-store search, called exactly when the old store
// serves: always in off, first in shadow (its result is returned
// byte-identical; the engine answer only feeds the diff log),
// and in memrie mode only as the degradation fallback when the
// engine is unresolved or errors. A healthy engine answer is
// authoritative in memrie mode, including an empty one: falling
// back on empty would mask exactly the gaps shadow mode exists
// to measure. Scope is the privacy scope verbatim; the engine
// filters in SQL before ranking, and scope "none" resolves to
// shared-only there, matching the old store's fail-closed rule.
//
// Read-only contract: this path never writes the old stores. The
// engine's recall bumps its own opened counters for returned
// hits (its ranking feedback, the analogue of the old open
// credit); there is no protocol flag to suppress that, so a
// shadow comparison is not perfectly side-effect free inside
// the engine database.
func RecallSearch(ctx context.Context, bin, query, scope, tier string, old func() (string, error)) (string, error) {
	return RecallSearchSession(ctx, bin, query, scope, tier, "", old)
}

// RecallSearchSession is RecallSearch with the calling session,
// so the carried entity hint rides the engine leg and the top
// hit's entity refreshes the carry, same scope rule as match.
func RecallSearchSession(ctx context.Context, bin, query, scope, tier, session string, old func() (string, error)) (string, error) {
	mode := ModeFromEnv()
	if mode == ModeOff {
		return old()
	}
	if mode == ModeShadow {
		out, err := old()
		shadowRecallCompare(ctx, bin, query, scope, tier, session, out)
		return out, err
	}
	if bin == "" {
		logger.Get().Info("memrie recall degraded (binary unresolved); old memory stores serve")
		return old()
	}
	res, err := Shared(bin).RecallHint(ctx, query, scope, tier, CurrentEntityHint(session, scope))
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie recall degraded (%v); old memory stores serve", err))
		return old()
	}
	kept, _ := FilterRecall(res.Hits, scope, false)
	RecordTopEntity(session, scope, TopEntity(kept))
	return RenderRecall(StripMediaForScope(kept, scope)), nil
}

// RecallSearchAsOf is the temporal search: only the engine can
// answer validity windows, so off mode and degradation say so
// plainly instead of serving current facts as history.
func RecallSearchAsOf(ctx context.Context, bin, query, scope, tier string, asOfMs int64, history bool) (string, error) {
	if ModeFromEnv() == ModeOff || bin == "" {
		return "As-of recall needs the Memrie engine (CERAA_MEMORY_ENGINE is off or the binary is unresolved); current memory was not substituted.", nil
	}
	res, err := Shared(bin).RecallAsOf(ctx, query, scope, tier, asOfMs, history)
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie as-of recall degraded (%v)", err))
		return "As-of recall degraded; current memory was not substituted for history.", nil
	}
	kept, _ := FilterRecall(res.Hits, scope, history)
	return RenderRecall(StripMediaForScope(kept, scope)), nil
}

var recallClaimIDRe = regexp.MustCompile(`clm_[0-9a-f]+`)

// shadowRecallCompare logs the engine answer beside the old one
// without touching what the caller returns. Old hit ids are the
// claim ids the old output names; archive entry lines carry no
// ids, so the diff is claim-shaped, like the turn instrumentation.
func shadowRecallCompare(ctx context.Context, bin, query, scope, tier, session, oldOut string) {
	if bin == "" {
		return
	}
	res, err := Shared(bin).RecallHint(ctx, query, scope, tier, CurrentEntityHint(session, scope))
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie recall shadow degraded (%v); old result served", err))
		return
	}
	if kept, _ := FilterRecall(res.Hits, scope, false); len(kept) > 0 {
		RecordTopEntity(session, scope, TopEntity(kept))
	}
	newIDs := make([]string, 0, len(res.Hits))
	for _, h := range res.Hits {
		newIDs = append(newIDs, h.ID)
	}
	onlyOld, onlyNew := DiffIDs(recallClaimIDRe.FindAllString(oldOut, -1), newIDs)
	logger.Get().Info(fmt.Sprintf(
		"memrie recall shadow scope=%s old=%dch new_hits=%d only_old=%d only_new=%d",
		scope, len(oldOut), len(res.Hits), len(onlyOld), len(onlyNew)))
}

// RecallClaim opens one claim by id under the mode flag, same
// contract as RecallSearch. The protocol has no get-by-id
// method, so the engine leg is a recall query for the id with an
// exact-id filter; a miss is a degradation, not an answer, and
// the old store decides. That keeps a claim the engine never
// ingested readable in memrie mode instead of reporting it gone.
func RecallClaim(ctx context.Context, bin, claimID, scope, tier string, old func() (string, error)) (string, error) {
	mode := ModeFromEnv()
	if mode == ModeOff {
		return old()
	}
	if mode == ModeShadow {
		out, err := old()
		if bin != "" {
			if hit, found, herr := engineClaim(ctx, bin, claimID, scope, tier); herr != nil {
				logger.Get().Info(fmt.Sprintf("memrie recall claim shadow degraded (%v); old result served", herr))
			} else {
				logger.Get().Info(fmt.Sprintf(
					"memrie recall claim shadow scope=%s id=%s old_found=%v engine_found=%v",
					scope, claimID, err == nil, found && hit.ID == claimID))
			}
		}
		return out, err
	}
	if bin == "" {
		logger.Get().Info("memrie recall claim degraded (binary unresolved); old memory stores serve")
		return old()
	}
	hit, found, err := engineClaim(ctx, bin, claimID, scope, tier)
	if found {
		hit = StripMediaForScope([]Hit{hit}, scope)[0]
	}
	if err != nil || !found {
		logger.Get().Info(fmt.Sprintf("memrie recall claim degraded (found=%v err=%v); old memory stores serve", found, err))
		return old()
	}
	return RenderRecallClaim(hit), nil
}

func engineClaim(ctx context.Context, bin, claimID, scope, tier string) (Hit, bool, error) {
	res, err := Shared(bin).Recall(ctx, claimID, scope, tier)
	if err != nil {
		return Hit{}, false, err
	}
	kept, _ := FilterRecall(res.Hits, scope, false)
	for _, h := range kept {
		if h.ID == claimID {
			return h, true, nil
		}
	}
	return Hit{}, false, nil
}

// RenderRecall renders engine hits for the recall tool: one line
// per hit with kind, id, status and provenance, bounded so a
// broad query cannot flood the turn. Superseded hits stay
// visible and marked; the engine never returns forgotten ones.
func RenderRecall(hits []Hit) string {
	if len(hits) == 0 {
		return "No match in stored memory."
	}
	const capChars = 6000
	var b strings.Builder
	for i, h := range hits {
		line := recallHitLine(h)
		if b.Len() > 0 && b.Len()+len(line)+1 > capChars {
			fmt.Fprintf(&b, "\n(%d more matches not shown; narrow the search)", len(hits)-i)
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String()
}

func recallHitLine(h Hit) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s %s", h.Kind, h.ID)
	if h.Status != "" && h.Status != "active" {
		fmt.Fprintf(&b, " (%s)", h.Status)
	}
	b.WriteString(": ")
	b.WriteString(h.Text)
	b.WriteString(renderMediaRef(h))
	if h.Status == "undetermined" {
		b.WriteString(" This is unsettled, with conflicting versions, so do not treat it as decided.")
	}
	if h.Historical {
		b.WriteString(" That was true then, and may not be now.")
	}
	if h.ValidFrom > 0 || h.ValidTo > 0 {
		from, to := "?", "present"
		if h.ValidFrom > 0 {
			from = time.UnixMilli(h.ValidFrom).UTC().Format("2006-01-02")
		}
		if h.ValidTo > 0 {
			to = time.UnixMilli(h.ValidTo).UTC().Format("2006-01-02")
		}
		fmt.Fprintf(&b, " (true from %s to %s)", from, to)
	}
	var prov []string
	if h.Session != "" {
		prov = append(prov, "session "+h.Session)
	}
	if h.Source != "" {
		prov = append(prov, "source "+h.Source)
	}
	if h.RecordedAt > 0 {
		prov = append(prov, time.UnixMilli(h.RecordedAt).UTC().Format("2006-01-02"))
	}
	if len(prov) > 0 {
		fmt.Fprintf(&b, " [%s]", strings.Join(prov, ", "))
	}
	return b.String()
}

// RenderRecallClaim renders one engine claim with its provenance,
// mirroring the old store's claim rendering so a superseded or
// undetermined claim reads as retired, not as current fact.
func RenderRecallClaim(h Hit) string {
	var b strings.Builder
	fmt.Fprintf(&b, "claim %s (%s, %s, scope %s)\n%s%s\n", h.ID, h.Kind, h.Status, h.Scope, h.Text, renderMediaRef(h))
	if h.Source != "" || h.Session != "" {
		day := ""
		if h.RecordedAt > 0 {
			day = time.UnixMilli(h.RecordedAt).UTC().Format("2006-01-02")
		}
		fmt.Fprintf(&b, "source: %s session %s, %s\n", h.Source, h.Session, day)
	}
	if h.Status == "undetermined" {
		b.WriteString("This is unsettled: there are conflicting versions, so do not treat it as decided.\n")
	}
	return strings.TrimSpace(b.String())
}

// RunConsolidation routes one background maintenance pass by
// mode. oldPass is the old-store consolidation (bond.md, detail
// index, people/group pages, optional prose rewrite):
//
//   - off: oldPass only; the engine is never spawned.
//   - shadow: oldPass, then engine consolidation for comparison.
//     The engine pass writes only its database, so the old store
//     remains the sole owner of bond.md and the notes tree and
//     nothing races the files.
//   - memrie: engine consolidation only; oldPass never runs, so
//     bond.md, the index and the pages are engine-owned and the
//     old files stay frozen as the rollback. An unresolved or
//     failing engine logs and leaves the files untouched rather
//     than falling back to old writes: a fallback write would
//     split ownership, and the next healthy pass (hash-gated in
//     the engine) converges. Reads degrade to the frozen files
//     meanwhile, which is stale, never split-brain.
func RunConsolidation(ctx context.Context, bin string, oldPass func()) {
	mode := ModeFromEnv()
	if mode == ModeOff {
		oldPass()
		return
	}
	if mode == ModeShadow {
		oldPass()
	}
	if bin == "" {
		logger.Get().Info(fmt.Sprintf("memrie consolidation degraded (binary unresolved, mode=%s); no engine pass", mode))
		return
	}
	res, err := Shared(bin).Consolidate(ctx)
	if err != nil {
		logger.Get().Info(fmt.Sprintf("memrie consolidation degraded (%v, mode=%s)", err, mode))
		return
	}
	logger.Get().Info(fmt.Sprintf(
		"memrie consolidation mode=%s changed=%v deduped=%v backfilled=%v pruned_vectors=%v",
		mode, res["changed"], res["deduped"], res["backfilled"], res["pruned_vectors"]))
}
