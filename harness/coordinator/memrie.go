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

var oldClaimIDRe = regexp.MustCompile(`claim (clm_[0-9a-f]+)`)

func oldClaimIDs(block string) []string {
	var ids []string
	for _, m := range oldClaimIDRe.FindAllStringSubmatch(block, -1) {
		ids = append(ids, m[1])
	}
	return ids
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
	return memrie.Consult(context.Background(), bin, query, scope, r.memrieTier(),
		r.cfg.SessionID, oldBlock, oldClaimIDs(oldBlock), r.tierBudgets().RelatedChars, bondAge)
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

func (r *Runner) memrieHotDelta(oldBlock, scope string, since time.Time, shown map[string]bool) (string, []string) {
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
	return memrie.HotDeltaBlock(context.Background(), bin, scope, r.memrieTier(), since, shownIDs, oldBlock)
}
