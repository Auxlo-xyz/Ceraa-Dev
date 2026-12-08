package llm

import "testing"

// Provider-reported usage is taken as stated. No local prompt count is made
// or compared against it, so even a figure that looks cumulative is recorded
// exactly as reported.
func TestReconcileUsageTrustsProviderFigures(t *testing.T) {
	usage := UsageInfo{InputTokens: 47_513_540, CachedInputTokens: 100_532_640}
	trust := ReconcileUsage(usage)
	if !trust.Trusted {
		t.Fatal("provider figures were marked untrusted without a local comparison")
	}
	if trust.Reported != usage.InputTokens {
		t.Errorf("reported figure not preserved: reported=%d, want %d", trust.Reported, usage.InputTokens)
	}
	if trust.LocalInput != 0 {
		t.Errorf("LocalInput = %d, want 0 (no local count is made)", trust.LocalInput)
	}
	if trust := ReconcileUsage(UsageInfo{}); !trust.Trusted {
		t.Error("empty usage was marked untrusted")
	}
}

// The point of the whole exercise: an untrusted figure must not yield a ratio.
// Cached and input are both possibly-cumulative, so their quotient drifts toward
// 1 by itself and reports excellent caching for a request that was never cached.
func TestCacheReadRatioForWithholdsUntrustedFigures(t *testing.T) {
	usage := UsageInfo{InputTokens: 100, CachedInputTokens: 99}
	if got := usage.CacheReadRatioFor(UsageTrust{Trusted: false}); got != 0 {
		t.Errorf("CacheReadRatioFor on untrusted usage = %v, want 0", got)
	}
	if got := usage.CacheReadRatioFor(UsageTrust{Trusted: true}); got < 0.98 {
		t.Errorf("CacheReadRatioFor on trusted usage = %v, want ~0.99", got)
	}
}
