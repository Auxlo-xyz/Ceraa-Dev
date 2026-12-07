package compaction

import (
	"testing"
	"time"
)

// A session idle a minute on an hour TTL must keep its entry: folding now
// would spend a memory request to replace a cache that has not lapsed.
func TestIdleCompactLeavesAFreshSessionAlone(t *testing.T) {
	now := time.Now()
	got := DecideIdleCompact(now, now.Add(-time.Minute), time.Hour, 60000, 60000, 0)
	if got.Fold {
		t.Errorf("folded a session idle a minute: %s", got.Reason)
	}
}

// The property the feature exists for: idle past 90% of the TTL, large, with
// new content since any fold. The memory writer's read is still a cache read, and
// the returning turn reprocesses the memory instead of the conversation.
func TestIdleCompactFoldsAtTheCacheSeam(t *testing.T) {
	now := time.Now()
	got := DecideIdleCompact(now, now.Add(-55*time.Minute), time.Hour, 60000, 60000, 0)
	if !got.Fold {
		t.Errorf("did not fold a session idle 55m of a 1h TTL: %s", got.Reason)
	}
}

// Folding a small session spends a memory request to save almost
// nothing: the fold keeps eight thousand tokens plus a memory, so below the
// floor the before and after are nearly the same size.
func TestIdleCompactRefusesASmallSession(t *testing.T) {
	now := time.Now()
	got := DecideIdleCompact(now, now.Add(-2*time.Hour), time.Hour, IdleMinTokens-1, IdleMinTokens, 0)
	if got.Fold {
		t.Errorf("folded a session below the floor: %s", got.Reason)
	}
}

// The idempotency rule: after a fold the post-checkpoint content is small, so
// the same idle episode never folds twice, across sweeps and across restarts,
// with no persisted cursor to keep.
func TestIdleCompactFoldsOneIdleEpisodeOnce(t *testing.T) {
	now := time.Now()
	lastActive := now.Add(-2 * time.Hour)
	if got := DecideIdleCompact(now, lastActive, time.Hour, 60000, MinFoldGrowthTokens, 0); !got.Fold {
		t.Fatalf("did not fold %s", got.Reason)
	}
	if got := DecideIdleCompact(now, lastActive, time.Hour, 60000, MinFoldGrowthTokens-1, 0); got.Fold {
		t.Errorf("folded twice with no new content: %s", got.Reason)
	}
}

// No known lifetime means no known seam. Folding anyway would spend on a guess
// about when the entry lapses.
func TestIdleCompactRefusesWithoutACacheLifetime(t *testing.T) {
	now := time.Now()
	got := DecideIdleCompact(now, now.Add(-2*time.Hour), 0, 60000, 60000, 0)
	if got.Fold {
		t.Errorf("folded with no cache lifetime: %s", got.Reason)
	}
}

// A file mtime in the future is clock skew, not idleness. Clamp it to now
// rather than folding a session that just spoke.
func TestIdleCompactTreatsAFutureTimestampAsNow(t *testing.T) {
	now := time.Now()
	got := DecideIdleCompact(now, now.Add(time.Minute), time.Hour, 60000, 60000, 0)
	if got.Fold {
		t.Errorf("folded a session active in the future: %s", got.Reason)
	}
}

// The seam is 90% of whatever TTL the provider serves, not a hardcoded hour: a
// five-minute entry lapses long before an hourly sweep would notice it.
func TestIdleCompactSeamFollowsTheProviderTTL(t *testing.T) {
	now := time.Now()
	if got := DecideIdleCompact(now, now.Add(-4*time.Minute), 5*time.Minute, 60000, 60000, 0); got.Fold {
		t.Errorf("folded at 80%% of a 5m TTL: %s", got.Reason)
	}
	if got := DecideIdleCompact(now, now.Add(-5*time.Minute), 5*time.Minute, 60000, 60000, 0); !got.Fold {
		t.Errorf("did not fold past 90%% of a 5m TTL: %s", got.Reason)
	}
}

// Below a third of the window the folded form is nearly the same size as the
// original, and the fold rewrites the checkpoint, which costs the next turn
// its whole cached prefix: refuse until the session is big enough to gain.
func TestIdleCompactRefusesBelowTheActivationThreshold(t *testing.T) {
	now := time.Now()
	lastActive := now.Add(-2 * time.Hour)
	if got := DecideIdleCompact(now, lastActive, time.Hour, 59000, 60000, 200000); got.Fold {
		t.Errorf("folded at 29.5%% of the window: %s", got.Reason)
	}
	if got := DecideIdleCompact(now, lastActive, time.Hour, 61000, 60000, 200000); !got.Fold {
		t.Errorf("did not fold at 30.5%% of the window: %s", got.Reason)
	}
}
