package telegram

import (
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// A session's board summary must show everything it ever did: the lifetime
// block folded in by pruning, added to the kept window.
func TestWebSessionStatsFoldsLifetime(t *testing.T) {
	sess := &sessionstore.Session{ID: "s1", Operations: []sessionstore.Operation{{ID: "o"}}}
	sess.Lifetime = &sessionstore.LifetimeStats{Runs: 9, ToolCalls: 4, InputTokens: 90, OutputTokens: 9, SpendUSD: 1.5, Models: map[string]int64{"m": 99}}
	sess.Runs = []sessionstore.Run{{ID: "r", Status: sessionstore.RunCompleted, Usage: llm.UsageInfo{InputTokens: 10, OutputTokens: 1}, PricingModel: "m"}}
	summary, _ := webSessionStats(sess, map[string]*endpointAggregate{})
	if summary["runs"].(int) != 10 || summary["tool_calls"].(int) != 5 {
		t.Fatalf("runs=%v tool_calls=%v, want 10/5", summary["runs"], summary["tool_calls"])
	}
	if summary["input_tokens"].(int) != 100 || summary["output_tokens"].(int) != 10 {
		t.Fatalf("tokens in=%v out=%v, want 100/10", summary["input_tokens"], summary["output_tokens"])
	}
	if got := summary["models"].(map[string]int)["m"]; got != 110 {
		t.Fatalf("model tokens=%d, want 110", got)
	}
	if spend := summary["spend_usd"].(float64); spend < 1.49 || spend > 1.51 {
		t.Fatalf("spend=%v, want ~1.5", spend)
	}
}
