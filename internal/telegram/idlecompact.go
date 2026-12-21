package telegram

import (
	"context"
	"fmt"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal"
	"ceraa/internal/config"
	"ceraa/internal/logger"
)

// idleCompactInterval is how often idle sessions are checked for folding.
//
// Five minutes against an hour TTL means a crossing session is caught at most
// a twelfth of a TTL past the seam: still warm, so the fold's read is still a
// cache read. Shorter would catch the seam more precisely and wake the daemon
// more often for sessions that have nothing to fold.
const idleCompactInterval = 5 * time.Minute

// watchIdleSessions folds long idle sessions before their prompt-cache entry
// lapses, so a returning turn reprocesses the summary instead of the whole
// conversation.
//
// It is the complement of the keepalive: cachewarm spends a one-token refresh
// to hold the entry while the owner is likely to return (up to an hour), and
// this spends one summarisation to shrink the session once they have not. The
// fold runs while the entry is still alive, which is what makes the fold
// itself cheap: the summariser replays the live conversation, and a live
// prefix is a cache read.
//
// Only sessions bound to a chat are visited: they are the conversations with
// an owner who can return. A session with a run in flight is skipped, because
// the runner holds that transcript in memory and a second writer saving under
// it would lose turns. Silent by design: it repairs cost, not correctness, and
// a message every few minutes would be worse than the spend it prevents.
//
// The same sweep carries the micro-harvest flush for sessions that will
// never fold: small or abandoned conversations whose durable facts a
// compaction harvest would never reach. The fold wins when both are
// due, and a session a fold is coming for is left to the fold, whose
// summary harvests the head and whose save would otherwise be delayed
// past the cache seam by the flush's own write.
func watchIdleSessions() {
	ticker := time.NewTicker(idleCompactInterval)
	defer ticker.Stop()
	for {
		select {
		case <-shutdown.Done():
			return
		case <-ticker.C:
		}
		sweepIdleSessions(time.Now())
	}
}

// sweepIdleSessions folds every bound session the idle decision claims. One
// pass, serially: folds are rare (the growth gate admits one per idle
// episode) and a serial pass can never fold two sessions against each other.
func sweepIdleSessions(now time.Time) {
	cfg, err := config.Load()
	if err != nil {
		logger.Warn("idle compaction: " + err.Error())
		return
	}
	store, err := configuredStore()
	if err != nil {
		logger.Warn("idle compaction: " + err.Error())
		return
	}
	providerID := cfg.EffectiveProviderID()
	provider := activeProviderConfig(cfg, providerID)
	modelConfig := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
	modelConfig.PromptCacheMode = provider.PromptCacheMode
	modelConfig.PromptCacheTTL = provider.PromptCacheTTL
	modelConfig.ServiceTier = provider.ServiceTier
	ttl := llm.PromptCacheTTLFor(modelConfig)
	// Memory maintenance rides the same idle sweep: bond.md core and
	// detail index, people/group pages. Hash-gated inside, so an
	// unchanged memory costs no model call and writes nothing.
	internal.ConsolidateMemoryBackground(modelConfig)
	for chatID, sessionID := range defaultState.activeSessionIDs() {
		if _, running := activeRuns.Load(chatID); running {
			continue
		}
		sweepIdleSession(cfg, store, chatID, sessionID, now, ttl)
	}
}

// sweepIdleSession folds one session if it is idle past the cache seam,
// or micro-harvests it if it is idle past the flush threshold and no
// fold is coming for it. A run in flight is the caller's to exclude.
func sweepIdleSession(cfg *config.Config, store *sessionstore.Store, chatID int64, sessionID string, now time.Time, ttl time.Duration) {
	lastActive, err := store.LastModified(sessionID)
	if err != nil {
		return
	}
	idle := now.Sub(lastActive)
	seamReached := ttl > 0 && idle >= time.Duration(float64(ttl)*compaction.IdleCompactFraction)
	microDue := idle >= compaction.MicroHarvestIdleAfter
	// Both decisions are known to be no before the session is read: a
	// session idle short of the seam and short of the flush threshold
	// is left alone without paying the full read.
	if !seamReached && !microDue {
		return
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		logger.Warn(fmt.Sprintf("idle compaction %s: %s", sessionID, err.Error()))
		return
	}
	if sess.ID != sessionID {
		return
	}
	compactor := newCompactor(cfg, cfg.EffectiveProviderID(), sessionID)
	// A profile whose credential lives in the encrypted store (cline, codex,
	// hermes) carries no APIKey for the static client to send, and the gateway
	// answers such a request with its canned re-auth 401. Resolve the provider
	// the way a run does, per attempt, so the fold rides the same credential
	// the chat turns use.
	compactor.ResolveModel = providerModelResolver(activeProviderConfig(cfg, cfg.EffectiveProviderID()), sessionID)
	compactor.PrivacyScope = telegramPrivacyScope(chatID)
	tokens, growth, limit := compactor.ReportedContext(sess), compactor.GrowthSinceCheckpoint(sess), compactor.ContextWindow()
	decision := compaction.DecideIdleCompact(now, lastActive, ttl, tokens, growth, limit)
	if !decision.Fold {
		if !microDue {
			return
		}
		// A session big enough to fold, with growth enough to fold,
		// whose seam has not arrived yet: the fold is coming and its
		// summary harvests the head. Flushing now would spend a second
		// call on the same stretch and its watermark save would move
		// the mtime the seam is measured from, pushing the fold past
		// the cache lapse it exists to beat. The retained tail stays
		// dirty behind the fold's watermark and flushes on a later
		// idle episode.
		if ttl > 0 && !seamReached && tokens >= compaction.IdleMinTokens && growth >= compaction.MinFoldGrowthTokens {
			return
		}
		microHarvestSession(cfg, store, chatID, sess, now, "idle", true)
		return
	}
	// In-band like the Mini App button: the summariser sees the conversation
	// as the run saw it, on the still-warm prefix. Without a project there is
	// no live request to build, and the cold summariser stands in: a
	// full-price fold now still beats a full-price rewrite on every later turn.
	if builder, err := webLiveRequest(cfg, store, sess); err != nil {
		logger.Warn(fmt.Sprintf("idle compaction %s: %s", sessionID, err.Error()))
		return
	} else if builder != nil {
		compactor.LiveRequest = builder
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	folded, err := compactor.Compact(ctx, sess)
	if err != nil {
		logger.Warn(fmt.Sprintf("idle compaction %s: %s", sessionID, err.Error()))
		return
	}
	if !folded {
		return
	}
	// Persisting is what makes this a compaction rather than a preview: the
	// summary is discarded when the request ends, and the next run re-reads
	// the full history just paid to fold. The write also moves the file's
	// mtime, which retires this idle episode so the next sweep leaves it alone
	// even before the growth gate would.
	if err := store.Save(sess); err != nil {
		logger.Warn(fmt.Sprintf("idle compaction %s: %s", sessionID, err.Error()))
		return
	}
	// A pending keepalive for this session now names a stale signature and
	// refuses itself on arrival, so there is nothing to disarm: the refresh
	// checks the signature before spending anything.
	logger.Info(fmt.Sprintf("idle compaction session=%s folded_idle=%s outcome=%s reported=%d growth=%d limit=%d", sessionID, now.Sub(lastActive).Round(time.Minute), compactor.LastOutcome, tokens, growth, limit))
}
