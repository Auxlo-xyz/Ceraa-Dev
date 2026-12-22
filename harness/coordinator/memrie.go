package coordinator

import (
	"context"
	"regexp"
	"sync"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/memrie"
	"ceraa/internal/provision"
)

// The Memrie dual-run seams. Provisioning (a possible download)
// and migration run once in the background, never on a turn: a
// turn only consults an already-resolved binary under the client
// deadline, and every failure serves the old stores.

var memrieKickOnce sync.Once

func (r *Runner) sessionsDir() string {
	if r.store == nil {
		return ""
	}
	return r.store.Dir()
}

func kickMemrie(sessionsDir string) {
	if memrie.ModeFromEnv() == memrie.ModeOff {
		return
	}
	memrieKickOnce.Do(func() {
		go func() {
			bin, ok := provision.EnsureMemrie()
			if !ok || bin == "" {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			_, _, _ = memrie.Shared(bin).EnsureMigrated(ctx, memrie.DefaultLayout(sessionsDir))
		}()
	})
}

// oldClaimLineRe reads the claim lines the old matcher renders
// ("- claim clm_x (constraint): ...", undetermined variant
// included): id plus claim type is the metadata the shadow
// classifier needs, and status is active by construction
// because MatchClaims only surfaces active claims. The privacy
// stamp is not in the block and stays unknown; scope verdicts
// run on the engine hits, which carry their stamp.
var oldClaimLineRe = regexp.MustCompile(`- claim (clm_[0-9a-f]+) \(([a-z]+)\)( UNDETERMINED)?`)

func oldClaimMeta(block string) []memrie.HitMeta {
	var meta []memrie.HitMeta
	for _, m := range oldClaimLineRe.FindAllStringSubmatch(block, -1) {
		status := "active"
		if m[3] != "" {
			status = "undetermined"
		}
		meta = append(meta, memrie.HitMeta{ID: m[1], Kind: m[2], Status: status})
	}
	return meta
}

func (r *Runner) memrieTier() string {
	limit, _ := r.ContextLimit()
	return string(config.TierForModel(r.cfg.Model.Model, limit))
}

// memrieRelated dual-runs the related-memory block: shadow
// injects old and logs the diff, cutover injects the engine,
// degradation injects old. Scope "none" never consults: an
// unresolved run sees shared only in the old matcher, and the
// engine scope contract is owner/group/shared verbatim.
func (r *Runner) memrieRelated(oldBlock, query, scope string, bondAge time.Duration) string {
	if memrie.ModeFromEnv() == memrie.ModeOff || scope == "" || scope == config.PrivacyNone {
		return oldBlock
	}
	kickMemrie(r.sessionsDir())
	bin := provision.MemriePath()
	if bin == "" {
		return oldBlock
	}
	budgets := r.tierBudgets()
	return memrie.ConsultTurn(context.Background(), memrie.ConsultInput{
		Bin: bin, Query: query, Scope: scope, Tier: r.memrieTier(),
		Hint:    memrie.AdvanceEntityTurn(r.cfg.SessionID, scope),
		Session: r.cfg.SessionID, OldBlock: oldBlock, Old: oldClaimMeta(oldBlock),
		BudgetChars: budgets.RelatedChars,
		// The old block's item ceiling: claims, notes, and
		// memories each capped, so the engine block replacing
		// it must fit the same total.
		ItemCap: budgets.MaxClaims + budgets.MaxNotes + budgets.MaxMemories,
		BondAge: bondAge,
	})
}

func (r *Runner) memrieBond(oldBlock string, budget int) string {
	if memrie.ModeFromEnv() == memrie.ModeOff {
		return oldBlock
	}
	kickMemrie(r.sessionsDir())
	bin := provision.MemriePath()
	if bin == "" {
		return oldBlock
	}
	return memrie.BondBlock(context.Background(), bin, config.PrivacyOwner, r.memrieTier(), oldBlock, budget)
}

func (r *Runner) memrieHotDelta(oldBlock string, oldIDs []string, scope string, since time.Time, shown map[string]bool) (string, []string) {
	if memrie.ModeFromEnv() == memrie.ModeOff || scope == "" || scope == config.PrivacyNone {
		return oldBlock, nil
	}
	kickMemrie(r.sessionsDir())
	bin := provision.MemriePath()
	if bin == "" {
		return oldBlock, nil
	}
	shownIDs := make([]string, 0, len(shown))
	for id := range shown {
		shownIDs = append(shownIDs, id)
	}
	// Old overlay items are active constraints by construction
	// (config.HotDeltaBlock); marking them Hot makes an engine
	// drop a blocker, not a lexical difference.
	old := make([]memrie.HitMeta, 0, len(oldIDs))
	for _, id := range oldIDs {
		old = append(old, memrie.HitMeta{ID: id, Kind: "constraint", Status: "active", Hot: true})
	}
	capChars, maxItems := config.HotDeltaCap(config.ModelTier(r.memrieTier()))
	return memrie.HotDeltaTurn(context.Background(), memrie.HotDeltaInput{
		Bin: bin, Scope: scope, Tier: r.memrieTier(), Session: r.cfg.SessionID,
		Since: since, Shown: shownIDs, OldBlock: oldBlock, Old: old,
		BudgetChars: capChars, ItemCap: maxItems,
	})
}
