package coordinator

import (
	"ceraa/internal/envs"
	"encoding/json"
	"fmt"

	"ceraa/harness/llm"
	"ceraa/internal/logger"
	"ceraa/internal/textutil"
)

// runAccounting holds one run's token totals and decides what may be concluded
// from them.
//
// This was a closure inside the run loop, which made the policy untestable: the
// rules that decide whether a run is priced at all are the rules an operator is
// relying on when they read a cost, so they need to be a named unit that can be
// exercised directly rather than inferred from an end-to-end run.
//
// The central decision is that untrustworthy counts yield no cost. Not a corrected
// cost, not a cost with a caveat attached: no figure. We know precisely what we
// sent, because we counted it, and nothing about what the provider's number meant,
// so any total built from it would be invented. Reporting nothing is the honest
// outcome and is also the cheap one to act on.
type runAccounting struct {
	usage   llm.UsageInfo
	cost    llm.CostInfo
	trust   llm.UsageTrust
	pricing llm.ModelMetadata
	// priced reports whether pricing data is current, so an unpriced run is not
	// confused with an untrustworthy one.
	priced bool
	// requests counts model requests, so the cache log can number them.
	requests int
}

// traceCache is on by default because the question it answers - why the cache is
// not being hit - cannot be answered from a run total, and costs one line per
// request. Turn it off with CERAA_TRACE_CACHE=0.
var traceCache = envs.Raw("CERAA_TRACE_CACHE") != "0"

func ratio(cached, input int) float64 {
	if input <= 0 {
		return 0
	}
	// Same split-reporting convention as UsageInfo.CacheReadRatio: cached can
	// only exceed input when the endpoint counts fresh tokens alone, so that
	// comparison selects the denominator here too.
	if cached > input {
		return float64(cached) / float64(input+cached) * 100
	}
	return float64(cached) / float64(input) * 100
}

func newRunAccounting(pricing llm.ModelMetadata, priced bool) *runAccounting {
	return &runAccounting{
		trust:   llm.UsageTrust{Trusted: true},
		pricing: pricing,
		priced:  priced,
	}
}

// Add folds in one request's reported usage and prices it. The reported
// figure is taken as stated; no local prompt count is compared against it.
func (a *runAccounting) Add(delta llm.UsageInfo, raw *json.RawMessage) {
	// Per-request cache log. One line per model request, carrying the exact
	// figures the provider reported for that request alone, because the run total
	// cannot say *where* a prefix stops matching: 50% over a run is consistent
	// with every request missing half its context and with half the requests
	// missing all of it, and those need different fixes.
	a.requests++
	if traceCache && raw != nil {
		// The provider's own usage object, verbatim. Everything else in this log
		// is Ceraa's reading of it, and the reading is what is in question.
		// The raw field is last and may be empty, so it is appended rather
		// than formatted inline: a trailing space after req=N reads as a
		// dangling field.
		line := fmt.Sprintf("rawusage req=%d", a.requests)
		if truncated := truncateRaw(string(*raw)); truncated != "" {
			line += " usage=" + truncated
		}
		logger.Info(line)
	}
	if traceCache {
		logger.Info(fmt.Sprintf(
			"cache req=%d input_tokens=%d cached_tokens=%d cache_write_tokens=%d output_tokens=%d hit_pct=%.1f%%",
			a.requests, delta.InputTokens, delta.CachedInputTokens, delta.CacheWriteTokens, delta.OutputTokens,
			ratio(delta.CachedInputTokens, delta.InputTokens)))
	}
	a.usage.Add(delta)
	a.trust = llm.ReconcileUsage(a.usage)
	if !a.trust.Trusted {
		return
	}
	if a.priced {
		if cost, ok := a.pricing.Cost(delta); ok {
			a.cost.Add(cost)
		}
	}
}

func (a *runAccounting) Usage() llm.UsageInfo  { return a.usage }
func (a *runAccounting) Cost() llm.CostInfo    { return a.cost }
func (a *runAccounting) Trust() llm.UsageTrust { return a.trust }

// CacheReadRatio reports the hit rate only while the counts behind it hold up.
func (a *runAccounting) CacheReadRatio() float64 {
	return a.usage.CacheReadRatioFor(a.trust)
}

// truncateRaw keeps a usage payload on one log line without silently cutting a
// field off the end, where it would look like the provider had not sent it.
func truncateRaw(s string) string {
	return textutil.TruncateBytes(s, 700, "...TRUNCATED")
}
