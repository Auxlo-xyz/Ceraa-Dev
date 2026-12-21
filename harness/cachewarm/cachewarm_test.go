package cachewarm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestDecideRefusesSmallPrefix(t *testing.T) {
	d := Decide(time.Now(), time.Now(), DefaultTTL, MinPrefixTokens-1, Economics{InputPerMTok: 3, CacheReadPerMTok: 0.3})
	if d.Warm {
		t.Fatal("a prefix under the provider minimum was scheduled")
	}
	if d.Reason != "prefix too small to be worth a request" {
		t.Fatalf("unexpected reason: %s", d.Reason)
	}
}

func TestDecideRefusesParkedSession(t *testing.T) {
	now := time.Now()
	d := Decide(now, now.Add(-MaxWarmAge-time.Minute), DefaultTTL, 50000, Economics{InputPerMTok: 3, CacheReadPerMTok: 0.3})
	if d.Warm {
		t.Fatal("a session idle past the warm horizon was scheduled")
	}
	if d.Reason != "session idle past the warm horizon" {
		t.Fatalf("unexpected reason: %s", d.Reason)
	}
}

func TestDecideRefusesUnprofitableRefresh(t *testing.T) {
	now := time.Now()
	// A prefix at the size floor with a one-cent-per-million delta earns
	// thousandths of a cent per refresh, which is below both floors at once.
	d := Decide(now, now, DefaultTTL, MinPrefixTokens, Economics{InputPerMTok: 0.01, CacheReadPerMTok: 0})
	if d.Warm {
		t.Fatal("a refresh cheaper than its own floor was scheduled")
	}
	if d.Reason != "expected saving below the floor" {
		t.Fatalf("unexpected reason: %s", d.Reason)
	}
}

func TestDecideSchedulesAtRefreshFraction(t *testing.T) {
	now := time.Now()
	d := Decide(now, now, DefaultTTL, 50000, Economics{InputPerMTok: 3, CacheReadPerMTok: 0.3})
	if !d.Warm {
		t.Fatalf("a profitable refresh was refused: %s", d.Reason)
	}
	if want := time.Duration(float64(DefaultTTL) * RefreshFraction); d.Delay != want {
		t.Fatalf("delay = %s, want %s", d.Delay, want)
	}
}

func TestDecideSubtractsIdleTime(t *testing.T) {
	now := time.Now()
	// An hour-long entry refreshed at 90% has 54 minutes on the clock, so a
	// session idle for 20 of them needs a refresh in 34.
	d := Decide(now, now.Add(-20*time.Minute), DefaultExtendedTTL, 50000, Economics{InputPerMTok: 3, CacheReadPerMTok: 0.3})
	if !d.Warm {
		t.Fatalf("a profitable refresh was refused: %s", d.Reason)
	}
	if want := 34 * time.Minute; d.Delay != want {
		t.Fatalf("delay = %s, want %s", d.Delay, want)
	}
}

func TestDecideRefreshesImmediatelyWhenEntryLapsed(t *testing.T) {
	now := time.Now()
	// Idle past 90% of the TTL: the entry is gone, so the refresh is a write
	// rather than a read, and the choice is now or the full rewrite next turn.
	d := Decide(now, now.Add(-6*time.Minute), DefaultTTL, 50000, Economics{InputPerMTok: 3, CacheReadPerMTok: 0.3})
	if !d.Warm {
		t.Fatalf("a lapsed prefix was refused: %s", d.Reason)
	}
	if d.Delay != 0 {
		t.Fatalf("delay = %s, want 0", d.Delay)
	}
}

func TestEconomicsNoSeparateReadIsFree(t *testing.T) {
	// A provider that bills no cache-read rate bills the whole prompt either
	// way, so the saving is zero and the expected value is zero, not negative.
	e := Economics{InputPerMTok: 3, CacheReadPerMTok: 3}
	if got := e.AvoidedRewrite(100000); got != 0 {
		t.Fatalf("AvoidedRewrite = %v, want 0", got)
	}
}

// manualTimer is a timer the test fires by hand. Negative assertions ("the
// disarmed refresh did not fire") are then deterministic: the callback is
// invoked directly and must be refused, instead of sleeping and hoping a
// slow machine would have fired it by then.
type manualTimer struct {
	delay   time.Duration
	fn      func()
	stopped bool
}

func (m *manualTimer) Stop() bool {
	was := !m.stopped
	m.stopped = true
	return was
}

// manualClock hands a Warmer timers the test controls, in arm order.
type manualClock struct {
	mu     sync.Mutex
	timers []*manualTimer
	now    time.Time
}

func (c *manualClock) afterFunc(delay time.Duration, fn func()) timerHandle {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &manualTimer{delay: delay, fn: fn}
	c.timers = append(c.timers, timer)
	return timer
}

func (c *manualClock) clock() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) setNow(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

func (c *manualClock) timer(t *testing.T, index int) *manualTimer {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if index >= len(c.timers) {
		t.Fatalf("only %d timers were scheduled, want timer %d", len(c.timers), index)
	}
	return c.timers[index]
}

func (c *manualClock) scheduled() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

func manualWarmer(refresh Refresh) (*Warmer, *manualClock) {
	clock := &manualClock{now: time.Unix(1700000000, 0)}
	w := New(refresh, nil)
	w.afterFunc = clock.afterFunc
	w.now = clock.clock
	return w, clock
}

func TestWarmerArmDisarm(t *testing.T) {
	calls := 0
	w, clock := manualWarmer(func(ctx context.Context, signature string) error {
		calls++
		return nil
	})
	if w.Armed() {
		t.Fatal("a fresh warmer reports armed")
	}
	w.Arm("sig", time.Hour)
	if !w.Armed() {
		t.Fatal("Arm did not schedule")
	}
	w.Disarm()
	if w.Armed() {
		t.Fatal("Disarm left a pending refresh")
	}
	timer := clock.timer(t, 0)
	if !timer.stopped {
		t.Fatal("Disarm did not stop the pending timer")
	}
	// Fire the cancelled callback directly: even if it runs, it must be
	// refused. This is the deterministic form of the old sleep.
	timer.fn()
	if calls != 0 {
		t.Fatalf("a disarmed refresh fired %d times", calls)
	}
}

func TestWarmerArmReplacesPending(t *testing.T) {
	var fired []string
	w, clock := manualWarmer(func(ctx context.Context, signature string) error {
		fired = append(fired, signature)
		return nil
	})
	w.Arm("first", 30*time.Millisecond)
	w.Arm("second", 30*time.Millisecond)
	first, second := clock.timer(t, 0), clock.timer(t, 1)
	if !first.stopped {
		t.Fatal("re-arming did not stop the replaced timer")
	}
	// The replaced callback, fired by hand, must be refused; only the
	// replacement may refresh.
	first.fn()
	if len(fired) != 0 {
		t.Fatalf("the replaced refresh fired as %v", fired)
	}
	second.fn()
	if len(fired) != 1 || fired[0] != "second" {
		t.Fatalf("fired %v, want exactly [second]", fired)
	}
}

func TestWarmerNilSafe(t *testing.T) {
	var w *Warmer
	w.Arm("sig", time.Millisecond)
	w.Disarm()
	if w.Armed() {
		t.Fatal("a nil warmer reported armed")
	}
}

func TestWarmerRefreshErrorIsLoggedNotPanicked(t *testing.T) {
	done := make(chan struct{})
	w := New(func(ctx context.Context, signature string) error {
		defer close(done)
		return errors.New("boom")
	}, func(format string, args ...any) {})
	w.Arm("sig", time.Millisecond)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the refresh never ran")
	}
}

// The chain is the point of the recurring arm: a five-minute entry refreshed
// at 4.5 minutes used to die nine minutes after the turn it protected,
// because the single armed refresh went quiet after one fire. The re-arm
// runs on the same signature until the session has been idle an hour, and
// stops the moment it has not.

func TestWarmerRearmsUntilTheHorizon(t *testing.T) {
	calls := 0
	w, clock := manualWarmer(func(ctx context.Context, signature string) error {
		calls++
		return nil
	})
	base := clock.clock()
	// Horizon one warm-age after the last turn. Firing by hand walks the
	// chain: each fire re-arms while the injected clock is before the
	// horizon, and the first fire at or past it refreshes once and stops.
	w.ArmRecurring("sig", 0, 10*time.Millisecond, base)
	for i := 0; i < 3; i++ {
		clock.timer(t, i).fn()
		if !w.Armed() {
			t.Fatalf("the chain stopped after %d fires, before the horizon", i+1)
		}
	}
	if calls != 3 {
		t.Fatalf("chain fired %d times, want 3", calls)
	}
	clock.setNow(base.Add(MaxWarmAge + time.Minute))
	clock.timer(t, 3).fn()
	if calls != 4 {
		t.Fatalf("the fire past the horizon refreshed %d times total, want 4", calls)
	}
	if w.Armed() {
		t.Fatal("the warmer re-armed past the warm horizon")
	}
	if got := clock.scheduled(); got != 4 {
		t.Fatalf("%d timers scheduled, want 4: nothing may re-arm past the horizon", got)
	}
}

func TestWarmerOneShotFiresOnce(t *testing.T) {
	calls := 0
	w, clock := manualWarmer(func(ctx context.Context, signature string) error {
		calls++
		return nil
	})
	w.Arm("sig", time.Millisecond)
	timer := clock.timer(t, 0)
	timer.fn()
	// A second delivery of the same callback (a timer that raced its own
	// stop) must not refresh again.
	timer.fn()
	if calls != 1 {
		t.Fatalf("a one-shot refresh fired %d times, want once", calls)
	}
	if w.Armed() {
		t.Fatal("a one-shot warmer re-armed itself")
	}
	if got := clock.scheduled(); got != 1 {
		t.Fatalf("%d timers scheduled, want 1", got)
	}
}

func TestRegistryGivesEachSessionItsOwnWarmer(t *testing.T) {
	rg := NewRegistry(func(sessionID string) Refresh {
		return func(ctx context.Context, signature string) error { return nil }
	}, nil)
	a := rg.For("a")
	if a == nil {
		t.Fatal("For built nothing")
	}
	if again := rg.For("a"); again != a {
		t.Fatal("the same session got a second warmer, so a run would disarm a timer its own last run did not arm")
	}
	if b := rg.For("b"); b == a {
		t.Fatal("two sessions share a warmer, so they cancel each other again")
	}
	if rg.For("") != nil {
		t.Fatal("an empty session id built a warmer")
	}
}

func TestRegistryDropsWarmersIdlePastTheHorizon(t *testing.T) {
	rg := NewRegistry(func(sessionID string) Refresh {
		return func(ctx context.Context, signature string) error { return nil }
	}, nil)
	old := rg.For("old") // never armed: nothing pending, nothing recent
	_ = rg.For("new")    // its sweep walks the map and drops the idle one
	if again := rg.For("old"); again == old {
		t.Fatal("a warmer idle past the horizon was never dropped")
	}
}

// The refresh decision is a ratio of prices, not a dollar figure: the token
// count scales both sides of the comparison and cancels. That is what lets it be
// made for a model the catalogue does not carry, which is every model on a
// gateway that reports no catalogue entry.
func TestDecideIgnoresTheAbsolutePriceScale(t *testing.T) {
	now := time.Now()
	// Far enough apart that neither reading is at the dollar floor, so the only
	// thing that can decide is the ratio.
	cheap := Decide(now, now, DefaultTTL, 50000, Economics{InputPerMTok: 3, CacheReadPerMTok: 0.3})
	big := Decide(now, now, DefaultTTL, 50000, Economics{InputPerMTok: 3000, CacheReadPerMTok: 300})
	if cheap.Warm != big.Warm {
		t.Fatalf("the same discount decided differently at two price scales: %v vs %v (%s, %s)",
			cheap.Warm, big.Warm, cheap.Reason, big.Reason)
	}
	// Scaling the prices down until the dollar floor is the only thing left must
	// flip it, which is the floor doing its own separate job.
	floor := Decide(now, now, DefaultTTL, 50000, Economics{InputPerMTok: 3e-6, CacheReadPerMTok: 0.3e-6})
	if floor.Warm {
		t.Fatalf("a saving far below a cent was accepted: %s", floor.Reason)
	}
}

// A model with no catalogue price still gets the keepalive. This is the case
// that disabled it: every run on space-bunny-free logged "pricing unusable" and
// every idle gap lost the whole prompt cache.
func TestDecideWarmsAnUnpricedModel(t *testing.T) {
	now := time.Now()
	d := Decide(now, now, DefaultTTL, 100000, UnknownEconomics)
	if !d.Warm {
		t.Fatalf("an unpriced model was not kept warm: %s", d.Reason)
	}
}

// And the assumed discount is the conservative one: a provider that barely
// discounts caching must still be refused, because the saving would not pay for
// the refresh.
func TestDecideRefusesWhenTheAssumedDiscountWouldNotPay(t *testing.T) {
	now := time.Now()
	// Below ContinuationProbability*MinSavingsMultiple, i.e. no useful discount.
	d := Decide(now, now, DefaultTTL, 100000, Economics{InputPerMTok: 1.2, CacheReadPerMTok: 1})
	if d.Warm {
		t.Fatal("a refresh with almost nothing to save was scheduled")
	}
	if d.Reason != "expected saving below the floor" {
		t.Fatalf("unexpected reason: %s", d.Reason)
	}
}
