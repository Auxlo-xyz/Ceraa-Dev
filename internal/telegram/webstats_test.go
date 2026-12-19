package telegram

import (
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/sessiondb"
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

// Subagent children are not top-level sessions, but their token usage is
// real spend: the stats board splits main from subagent by kind and
// totals across both, so webStats must enumerate every session even
// though picker lists use ListTopLevel.
func TestWebStatsIncludesSubagentUsage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_SESSION_FILE", dir)
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("CERAA_FAZE_DIR", "")
	if err := sessiondb.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessiondb.Close() })

	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	save := func(sess *sessionstore.Session) {
		t.Helper()
		if err := store.Save(sess); err != nil {
			t.Fatal(err)
		}
	}
	save(&sessionstore.Session{
		ID: "tg-1", Version: 2,
		Runs: []sessionstore.Run{{ID: "r1", Status: sessionstore.RunCompleted,
			Usage: llm.UsageInfo{InputTokens: 100, OutputTokens: 10}}},
	})
	save(&sessionstore.Session{
		ID: "tg-1-sub-explore-1", ParentID: "tg-1", Kind: "explore", Version: 2,
		Runs: []sessionstore.Run{{ID: "r2", Status: sessionstore.RunCompleted,
			Usage: llm.UsageInfo{InputTokens: 40, OutputTokens: 5}}},
	})

	stats, err := webStats()
	if err != nil {
		t.Fatal(err)
	}
	totals := stats["totals"].(map[string]any)
	if got := totals["input_tokens"]; got != 140 {
		t.Fatalf("totals input_tokens = %v, want 140 (main 100 + subagent 40)", got)
	}
	if got := totals["output_tokens"]; got != 15 {
		t.Fatalf("totals output_tokens = %v, want 15 (main 10 + subagent 5)", got)
	}
	if got := totals["sessions"]; got != 1 {
		t.Fatalf("totals sessions = %v, want 1 top-level", got)
	}
	if got := totals["subagent_sessions"]; got != 1 {
		t.Fatalf("totals subagent_sessions = %v, want 1", got)
	}
	sessions := stats["sessions"].([]map[string]any)
	if len(sessions) != 2 {
		t.Fatalf("stats sessions = %d, want main + subagent child", len(sessions))
	}
	foundKind := false
	for _, s := range sessions {
		if s["kind"] == "explore" {
			foundKind = true
		}
	}
	if !foundKind {
		t.Fatalf("no subagent summary in stats sessions: %+v", sessions)
	}
}

// Chart points carry the run's request count so the daily usage board can
// total requests beside cost and tokens.
func TestWebSessionStatsPointsCarryRequests(t *testing.T) {
	sess := &sessionstore.Session{ID: "s1"}
	sess.Runs = []sessionstore.Run{{ID: "r", Status: sessionstore.RunCompleted, Requests: 7, UpdatedAt: time.Now(), Usage: llm.UsageInfo{InputTokens: 10}}}
	_, points := webSessionStats(sess, map[string]*endpointAggregate{})
	if len(points) != 1 || points[0]["req"] != 7 {
		t.Fatalf("points = %+v, want one point with req 7", points)
	}
}

// Context fill is the newest assistant turn's provider-reported request
// size, not lifetime totals: later user text and older turns do not count.
func TestWebSessionStatsContextUsedIsNewestAssistantReport(t *testing.T) {
	sess := &sessionstore.Session{ID: "s1", Messages: []sessionstore.Message{
		{Role: llm.RoleAssistant, Usage: llm.UsageInfo{InputTokens: 50000, OutputTokens: 100}},
		{Role: llm.RoleUser, Content: "next"},
		{Role: llm.RoleAssistant, Usage: llm.UsageInfo{InputTokens: 94208, OutputTokens: 0}},
		{Role: llm.RoleUser, Content: "pending"},
	}}
	summary, _ := webSessionStats(sess, map[string]*endpointAggregate{})
	if got := summary["context_used_tokens"]; got != 94208 {
		t.Fatalf("context_used_tokens = %v, want 94208", got)
	}
	empty, _ := webSessionStats(&sessionstore.Session{ID: "s2"}, map[string]*endpointAggregate{})
	if got := empty["context_used_tokens"]; got != 0 {
		t.Fatalf("empty context_used_tokens = %v, want 0 unknown", got)
	}
}
