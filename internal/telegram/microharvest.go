package telegram

import (
	"context"
	"fmt"
	"sync"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/logger"
)

// Session-close micro-harvest: the flush half of the idle sweep's
// trigger (harness/compaction/microharvest.go). A session the owner
// closes with /new or switches away from will never be visited by the
// idle sweep again, because the sweep only walks bound sessions, so
// closing is the last chance to harvest what it settled. The flush
// runs in the background: closing a session must feel instant, and a
// failed flush loses only the harvest, never the close. The
// transcript stays in the store as the episodic record either way.

// harvestInFlight holds session ids with a flush running, so an idle
// sweep and a session-close flush can never spend two calls on the
// same dirty window at once.
var harvestInFlight sync.Map

// flushHarvestOnSessionClose flushes the session being left, if its
// dirty window passes the gate. Safe to call with an empty or deleted
// id: the load inside answers both with nothing to do.
func flushHarvestOnSessionClose(chatID int64, sessionID string) {
	if sessionID == "" {
		return
	}
	go func() {
		// A run still writing the old session (a /new mid-run) owns
		// the transcript until it lands; flushing under it would
		// harvest a half-finished exchange and race its saves. Wait
		// for it, bounded: a run that outlives the bound keeps its
		// episodic record and loses only this flush.
		deadline := time.Now().Add(15 * time.Minute)
		for sessionRunActive(chatID, sessionID) {
			if time.Now().After(deadline) {
				logger.Warn(fmt.Sprintf("micro-harvest session=%s skipped: run still active at close", sessionID))
				return
			}
			select {
			case <-shutdown.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		cfg, err := config.Load()
		if err != nil {
			logger.Warn("micro-harvest: " + err.Error())
			return
		}
		store, err := configuredStore()
		if err != nil {
			logger.Warn("micro-harvest: " + err.Error())
			return
		}
		sess, err := store.Load(sessionID)
		if err != nil || sess.ID != sessionID {
			return
		}
		// Closing is the last chance, so a retry bench from an idle
		// failure does not apply here.
		microHarvestSession(cfg, store, chatID, sess, time.Now(), "session-close", false)
	}()
}

// sessionRunActive reports whether the chat's active run is writing
// the named session. A run on a different session (the owner already
// started talking in the new one) does not block the old flush.
func sessionRunActive(chatID int64, sessionID string) bool {
	value, ok := activeRuns.Load(chatID)
	if !ok {
		return false
	}
	run, ok := value.(*activeRun)
	return ok && run != nil && (run.sessionID == sessionID || run.sessionID == "")
}

// microHarvestSession flushes one loaded session when the gate passes.
// The gate is counted before anything is built, so a below-threshold
// session costs one transcript read the caller already paid. A failed
// attempt benches the session for MicroHarvestRetryAfter, persisted,
// so the idle sweep does not re-spend on every pass during an outage.
func microHarvestSession(cfg *config.Config, store *sessionstore.Store, chatID int64, sess *sessionstore.Session, now time.Time, reason string, respectRetry bool) {
	decision := compaction.DecideMicroHarvest(sess)
	if !decision.Flush {
		return
	}
	if respectRetry && sess.HarvestRetryAfter != nil && now.Before(*sess.HarvestRetryAfter) {
		return
	}
	if _, loaded := harvestInFlight.LoadOrStore(sess.ID, struct{}{}); loaded {
		return
	}
	defer harvestInFlight.Delete(sess.ID)

	compactor := newCompactor(cfg, cfg.EffectiveProviderID(), sess.ID)
	compactor.ResolveModel = providerModelResolver(activeProviderConfig(cfg, cfg.EffectiveProviderID()), sess.ID)
	compactor.PrivacyScope = telegramPrivacyScope(chatID)
	builder, err := webLiveRequest(cfg, store, sess)
	if err != nil || builder == nil {
		if err != nil {
			logger.Warn(fmt.Sprintf("micro-harvest %s: %s", sess.ID, err.Error()))
		}
		persistHarvestBench(store, sess.ID, now)
		return
	}
	compactor.LiveRequest = builder
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	result, err := compactor.MicroHarvest(ctx, sess)
	if err != nil {
		logger.Warn(fmt.Sprintf("micro-harvest %s (%s): %s", sess.ID, reason, err.Error()))
		persistHarvestBench(store, sess.ID, now)
		return
	}
	if !result.Flushed {
		return
	}
	persistHarvestWatermark(store, sess.ID, result.Covered)
	logger.Info(fmt.Sprintf("micro-harvest session=%s trigger=%s written=%d substantive=%d tool_turns=%d",
		sess.ID, reason, result.Written, decision.SubstantiveTurns, decision.ToolTurns))
}

// persistHarvestWatermark records a completed flush by
// reload-and-merge: the snapshot that was flushed may be stale by the
// time the model answers (the owner returned and a run appended), and
// saving it whole would clobber those turns. Only the watermark and
// the cleared bench move, onto the freshest record. A transcript that
// shrank under the flush was folded meanwhile, and the fold already
// re-anchored the watermark, so there is nothing to merge.
func persistHarvestWatermark(store *sessionstore.Store, sessionID string, covered int) {
	fresh, err := store.Load(sessionID)
	if err != nil || fresh.ID != sessionID || len(fresh.Messages) < covered {
		return
	}
	if fresh.HarvestWatermark >= covered && fresh.HarvestRetryAfter == nil {
		return
	}
	if fresh.HarvestWatermark < covered {
		fresh.HarvestWatermark = covered
	}
	fresh.HarvestRetryAfter = nil
	if err := store.Save(fresh); err != nil {
		logger.Warn(fmt.Sprintf("micro-harvest %s: persist watermark: %s", sessionID, err.Error()))
	}
}

// persistHarvestBench records a failed flush the same way, so the
// retry bound survives restarts and sweeps.
func persistHarvestBench(store *sessionstore.Store, sessionID string, now time.Time) {
	fresh, err := store.Load(sessionID)
	if err != nil || fresh.ID != sessionID {
		return
	}
	retry := now.Add(compaction.MicroHarvestRetryAfter)
	fresh.HarvestRetryAfter = &retry
	if err := store.Save(fresh); err != nil {
		logger.Warn(fmt.Sprintf("micro-harvest %s: persist retry bench: %s", sessionID, err.Error()))
	}
}
