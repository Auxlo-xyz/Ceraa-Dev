package llm

import "testing"

// A router that restates cumulative totals on every chunk must sum back to
// its final numbers, not a multiple of them.
func TestUsageIncrementCumulativeSnapshots(t *testing.T) {
	reports := []UsageInfo{
		{InputTokens: 100, TotalTokens: 100},
		{InputTokens: 100, OutputTokens: 1, TotalTokens: 101},
		{InputTokens: 100, OutputTokens: 5, TotalTokens: 105},
		{InputTokens: 100, OutputTokens: 5, TotalTokens: 105}, // repeated final object
	}
	var prev, sum UsageInfo
	for _, report := range reports {
		sum.Add(report.Increment(prev))
		prev.Merge(report)
	}
	if sum.InputTokens != 100 || sum.OutputTokens != 5 || sum.TotalTokens != 105 {
		t.Fatalf("summed increments = %+v, want input 100 output 5 total 105", sum)
	}
}

// A split endpoint sends input and output in separate reports; increments
// must keep both.
func TestUsageIncrementSplitReports(t *testing.T) {
	start := UsageInfo{InputTokens: 100, CachedInputTokens: 90, OutputTokens: 1}
	finish := UsageInfo{OutputTokens: 50}
	var prev, sum UsageInfo
	for _, report := range []UsageInfo{start, finish} {
		sum.Add(report.Increment(prev))
		prev.Merge(report)
	}
	if sum.InputTokens != 100 || sum.CachedInputTokens != 90 || sum.OutputTokens != 50 {
		t.Fatalf("summed increments = %+v, want input 100 cached 90 output 50", sum)
	}
}

// Merge replaces a cumulative snapshot and adds a distinct report.
func TestUsageMerge(t *testing.T) {
	var u UsageInfo
	u.Merge(UsageInfo{InputTokens: 100, OutputTokens: 1})
	u.Merge(UsageInfo{InputTokens: 100, OutputTokens: 7})
	if u.InputTokens != 100 || u.OutputTokens != 7 {
		t.Fatalf("after cumulative reports = %+v, want input 100 output 7", u)
	}
	u.Merge(UsageInfo{OutputTokens: 3})
	if u.OutputTokens != 10 {
		t.Fatalf("after split report output = %d, want 10", u.OutputTokens)
	}
}
