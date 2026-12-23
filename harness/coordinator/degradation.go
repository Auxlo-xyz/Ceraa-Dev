package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/logger"
)

// Degradation detection: the run-scoped score that turns scattered
// malformity (pseudo calls, repetition, truncation, corrective errors,
// duplicate work, thrash re-trips) into one decision.
//
// The decision is always a compaction fold, never a reset. A fold keeps
// the one standing memory, the capped user turns, and the retained
// tail, and archives the discarded head for recall. Clearing the
// session would throw away exactly the state the run needs to recover.
//
// Thresholds are deliberately small: two strong events (weight 2 each)
// or an equivalent mix fold the context before output collapses, while
// genuinely successful dispatched work decays the score so a model that
// recovers on its own is not folded for ancient history.

const degradationFoldScore = 4
const degradationMaxFoldsPerRun = 2

type degradationTracker struct {
	score        int
	folds        int
	foldAttempts int
	events       map[string]int
	successful   map[string]int
	successNote  map[string]bool
	prose        map[string]int
}

func newDegradationTracker() *degradationTracker {
	return &degradationTracker{
		events:      map[string]int{},
		successful:  map[string]int{},
		successNote: map[string]bool{},
		prose:       map[string]int{},
	}
}

// note records one degradation event and reports whether the score now
// demands a fold.
func (d *degradationTracker) note(kind string, weight int) bool {
	if d == nil || weight <= 0 {
		return false
	}
	d.events[kind]++
	d.score += weight
	return d.foldDue()
}

func (d *degradationTracker) foldDue() bool {
	return d != nil && d.score >= degradationFoldScore && d.foldAttempts < degradationMaxFoldsPerRun
}

// exhausted reports whether degradation kept scoring after the bounded
// folds were spent. Only then does the run force a final report; the
// fold is always tried first.
func (d *degradationTracker) exhausted() bool {
	return d != nil && d.score >= degradationFoldScore && d.foldAttempts >= degradationMaxFoldsPerRun
}

// progress decays the score on genuinely successful dispatched work.
// Structured-but-corrective calls never call this: dispatch alone is
// not progress.
func (d *degradationTracker) progress() {
	if d != nil && d.score > 0 {
		d.score--
	}
}

// foldDone clears the score after a successful fold: the context that
// produced the malformity is gone, so its evidence goes with it. The
// fold count stays, bounding folds per run.
func (d *degradationTracker) foldDone() {
	if d == nil {
		return
	}
	d.folds++
	d.score = 0
	d.events = map[string]int{}
	d.successful = map[string]int{}
	d.successNote = map[string]bool{}
	d.prose = map[string]int{}
}

// noteSuccessfulCall counts one successful dispatched call by
// summary-free fingerprint. It returns a pacing note at the third
// identical success and foldDue at the fifth: repeating the same
// successful read or check is a loop even though nothing failed.
func (d *degradationTracker) noteSuccessfulCall(call llm.StreamedToolCall) (string, bool) {
	if d == nil {
		return "", false
	}
	fp := callFingerprint(call.Name, call.Arguments)
	d.successful[fp]++
	n := d.successful[fp]
	if n >= 5 {
		d.score = degradationFoldScore
		return "", d.foldDue()
	}
	if n == 3 && !d.successNote[fp] {
		d.successNote[fp] = true
		return fmt.Sprintf("\n<pacing_breaker>\nThe same %s call has now succeeded %d times in this run with identical arguments. Do not repeat it: use the result already in context, take a materially different action, or report.\n</pacing_breaker>", call.Name, n), false
	}
	return "", false
}

// noteProse fingerprints one assistant prose turn and reports whether
// the same prose has now appeared three times this run.
func (d *degradationTracker) noteProse(text string) bool {
	if d == nil {
		return false
	}
	normalized := strings.Join(strings.Fields(text), " ")
	if len(normalized) < 40 {
		return false
	}
	sum := sha256.Sum256([]byte(normalized))
	key := hex.EncodeToString(sum[:12])
	d.prose[key]++
	if d.prose[key] >= 3 {
		return d.note("repeated-prose-turn", 2)
	}
	return false
}

// seedFromHistory scores recent assistant history so a session already
// poisoned by pseudo calls or repetition folds before the next request
// instead of waiting for fresh damage. Only the newest messages count:
// old noise behind a checkpoint is the fold's business already.
func (d *degradationTracker) seedFromHistory(sess *sessionstore.Session) bool {
	if d == nil || sess == nil {
		return false
	}
	start := len(sess.Messages) - 24
	if start < 0 {
		start = 0
	}
	for _, msg := range sess.Messages[start:] {
		if msg.Role != llm.RoleAssistant {
			continue
		}
		if containsPseudoCall(msg.Content) || containsPseudoCall(msg.Reasoning) {
			d.note("history-pseudo-call", 2)
		}
		if _, ok := collapseRepeatedProse(msg.Content); ok {
			d.note("history-repetition", 2)
		}
	}
	return d.foldDue()
}

// foldForDegradation runs one compaction fold for the tracker. It
// bypasses the memory-failure cooldown (FoldNow): degradation is the
// moment the fold is needed most, and a cooldown from an earlier
// failure must not bench it. Attempts are bounded per run so a broken
// memory writer cannot loop the run through fold attempts forever.
func (r *Runner) foldForDegradation(ctx context.Context, sess *sessionstore.Session, tracker *degradationTracker, reason string) bool {
	if r.cfg.Compactor == nil || tracker == nil || tracker.foldAttempts >= degradationMaxFoldsPerRun {
		return false
	}
	tracker.foldAttempts++
	logger.Warn(fmt.Sprintf("run %s degradation fold attempt %d: %s (score %d)", r.cfg.SessionID, tracker.foldAttempts, reason, tracker.score))
	if r.cb.OnCompactionStart != nil {
		r.cb.OnCompactionStart()
	}
	ok, err := r.cfg.Compactor.FoldNow(ctx, sess)
	if r.cb.OnCompactionDone != nil {
		r.cb.OnCompactionDone(ok, err)
	}
	if err != nil {
		logger.Warn(fmt.Sprintf("run %s degradation fold failed: %v", r.cfg.SessionID, err))
		return false
	}
	if !ok {
		// Nothing to fold (small session) or stub-only already applied
		// inside Compact. A stub-only fold returns ok; false here means
		// the history is too small to fold, so corrective re-ask is the
		// repair and the score stands for the next event.
		return false
	}
	r.instructions.Seen().Reset()
	// The fold bumped the prefix epoch: freeze the tool window for the
	// new epoch now, or toolDefs serves the live registry until the
	// next run and registry drift goes silent mid-run.
	if notice := r.syncToolWindow(sess); notice != "" {
		sess.Messages = append(sess.Messages, sessionstore.Message{Role: llm.RoleUser, Content: "[system note] " + notice})
	}
	if r.store != nil {
		if saveErr := r.store.Save(sess); saveErr != nil {
			logger.Warn(fmt.Sprintf("run %s degradation fold save failed: %v", r.cfg.SessionID, saveErr))
		}
	}
	tracker.foldDone()
	return true
}
