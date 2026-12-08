package coordinator

import (
	"testing"

	"ceraa/harness/llm"
)

// pricedMetadata is pricing that is current and has a real input rate.
func pricedMetadata() llm.ModelMetadata {
	return llm.ModelMetadata{
		PricingCurrent: true,
		Pricing: llm.ModelPricing{
			Input:  llm.TokenPrice{Base: "0.000003"},
			Output: llm.TokenPrice{Base: "0.000015"},
		},
	}
}

// Provider figures are priced as reported. No local count is compared
// against them, so a large reported total is priced at face value.
func TestProviderFiguresArePricedAsReported(t *testing.T) {
	acct := newRunAccounting(pricedMetadata(), true)
	acct.Add(llm.UsageInfo{InputTokens: 47_513_540, OutputTokens: 65_176}, nil)

	if !acct.Trust().Trusted {
		t.Fatal("provider figures were marked untrusted")
	}
	if acct.Trust().Reported != 47_513_540 {
		t.Errorf("reported figure not preserved: %d", acct.Trust().Reported)
	}
	if !acct.Cost().Known || acct.Cost().TotalUSD <= 0 {
		t.Errorf("reported figures were not priced: %+v", acct.Cost())
	}
}

// Usage is recorded exactly as reported, and accumulates across deltas.
func TestUsageAccumulatesAsReported(t *testing.T) {
	acct := newRunAccounting(pricedMetadata(), true)
	acct.Add(llm.UsageInfo{InputTokens: 50_000_000}, nil)
	acct.Add(llm.UsageInfo{InputTokens: 60_000_000, OutputTokens: 42}, nil)

	if got := acct.Usage().InputTokens; got != 110_000_000 {
		t.Errorf("InputTokens = %d, want 110000000", got)
	}
	if got := acct.Usage().OutputTokens; got != 42 {
		t.Errorf("OutputTokens = %d, want 42", got)
	}
}

// Missing pricing stays distinct: figures are trusted, cost is simply not
// known.
func TestMissingPricingIsNotUntrustedCounts(t *testing.T) {
	unpriced := newRunAccounting(pricedMetadata(), false)
	unpriced.Add(llm.UsageInfo{InputTokens: 100_000}, nil)
	if !unpriced.Trust().Trusted {
		t.Error("missing price data was reported as untrustworthy counts")
	}
	if unpriced.Cost().Known {
		t.Error("a run with no current pricing was reported as priced")
	}
}
