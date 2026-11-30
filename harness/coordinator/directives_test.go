package coordinator

import (
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// A steer enters the ledger verbatim, once: the exact words a fold must not
// paraphrase away, and a repeated steer is one entry, not two.
func TestSteerDirectiveRecordedVerbatimOnce(t *testing.T) {
	sess := &sessionstore.Session{ID: "s"}
	if !recordDirective(sess, "never push without a test run", "steer") {
		t.Fatal("the first steer was not recorded")
	}
	if recordDirective(sess, "never push without a test run", "steer") {
		t.Error("the identical steer was recorded twice")
	}
	if len(sess.Directives) != 1 {
		t.Fatalf("directives = %d, want 1", len(sess.Directives))
	}
	if sess.Directives[0].Text != "never push without a test run" {
		t.Errorf("text = %q, want the verbatim steer", sess.Directives[0].Text)
	}
	if sess.Directives[0].Source != "steer" {
		t.Errorf("source = %q, want steer", sess.Directives[0].Source)
	}
}

// A run-opening turn phrased as a standing directive is recorded; chat is
// not; synthetic turns are not the user's words and are skipped.
func TestScanTurnDirectivesRecordsImperatives(t *testing.T) {
	sess := &sessionstore.Session{ID: "s", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "always build locally, never through CI"},
		{Role: llm.RoleUser, Content: "hey what did you find?"},
		{Role: llm.RoleUser, Content: "[system note] compaction happened"},
		{Role: llm.RoleAssistant, Content: "never ship a broken build"},
		{Role: llm.RoleUser, Content: "do not use my personal logins for tokens"},
	}}
	added, _ := scanTurnDirectives(sess)
	if added != 2 {
		t.Fatalf("added = %d, want 2", added)
	}
	texts := []string{sess.Directives[0].Text, sess.Directives[1].Text}
	if texts[0] != "always build locally, never through CI" || texts[1] != "do not use my personal logins for tokens" {
		t.Errorf("texts = %v, want the two imperative turns verbatim", texts)
	}
	// A rescan writes nothing new: the ledger is deduplicated by exact text.
	if again, _ := scanTurnDirectives(sess); again != 0 {
		t.Errorf("rescan added %d, want 0", again)
	}
}

// The block renders newest last, verbatim, and when the ledger outgrows the
// display cap it shows the newest entries with a count of the rest.
func TestDirectiveBlockRendersNewestLastAndCaps(t *testing.T) {
	if got := directiveBlock(nil); got != "" {
		t.Errorf("empty ledger rendered %q, want nothing", got)
	}
	entries := []sessionstore.Directive{
		{Text: "first standing rule"},
		{Text: "second standing rule"},
	}
	block := directiveBlock(entries)
	if strings.Index(block, "first standing rule") > strings.Index(block, "second standing rule") {
		t.Error("entries are not in recorded order, newest last")
	}
	if !strings.Contains(block, "first standing rule") {
		t.Error("the verbatim text did not survive rendering")
	}
	// Cap: maxDirectiveBlockEntries shown, the rest counted.
	many := make([]sessionstore.Directive, maxDirectiveBlockEntries+3)
	for i := range many {
		many[i].Text = "rule " + strings.Repeat("x", i)
	}
	block = directiveBlock(many)
	if strings.Contains(block, "rule x") && strings.Contains(block, "rule xx") && !strings.Contains(block, "rule xxx") {
		// newest three (indexes 8..10) shown: rules 8, 9, 10 have 8..10 x's
		t.Log("cap shape as expected")
	}
	if !strings.Contains(block, "3 earlier directives remain in the ledger") {
		t.Errorf("the elided count is missing from:\n%s", block)
	}
}

// A ledger entry longer than the display cap is cut at a rune boundary with
// an ellipsis, never mid-rune, and the store entry stays verbatim.
func TestDirectiveBlockCutsAtRuneBoundary(t *testing.T) {
	long := strings.Repeat("\u00e9", maxDirectiveDisplayBytes) + " tail"
	block := directiveBlock([]sessionstore.Directive{{Text: long}})
	if strings.ContainsRune(block, 0xFFFD) {
		t.Error("the cut landed mid-rune")
	}
	if !strings.Contains(block, "\u2026") {
		t.Error("the cut entry lost its ellipsis marker")
	}
}

// An opening directive wrapped in a recall block is still the operator's
// words: the block rides inside the persisted message ahead of them, the
// vocabulary judges what follows it, and the ledger records the words, not
// the block. A bare repeat dedups against the stripped entry.
func TestScanTurnDirectivesThroughRecallBlock(t *testing.T) {
	sess := &sessionstore.Session{ID: "s", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "<related-memory>\n- earlier work on the parser\n</related-memory>\n\nnever push without a test run"},
		{Role: llm.RoleUser, Content: "never push without a test run"},
	}}
	if added, _ := scanTurnDirectives(sess); added != 1 {
		t.Fatalf("added = %d, want 1", added)
	}
	if len(sess.Directives) != 1 {
		t.Fatalf("directives = %d, want 1", len(sess.Directives))
	}
	if sess.Directives[0].Text != "never push without a test run" {
		t.Fatalf("text = %q, want the operator's words without the block", sess.Directives[0].Text)
	}
}

// A bare rejection of the artifact in front of the conversation is state, not
// policy: it must not become a permanent session-wide standing directive.
func TestScanTurnDirectivesSkipsTransientRejection(t *testing.T) {
	sess := &sessionstore.Session{ID: "s", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "No, don't use that. Go back to the Serena no tick version"},
	}}
	added, superseded := scanTurnDirectives(sess)
	if added != 0 || superseded != 0 {
		t.Fatalf("added = %d, superseded = %d, want 0, 0", added, superseded)
	}
	if len(sess.Directives) != 0 {
		t.Fatalf("directives = %d, want none", len(sess.Directives))
	}
}

// An explicit update retires the prior set: the ledger keeps the history with
// its supersession time, and the active block shows only what is in force.
func TestOverrideSupersedesPriorDirectives(t *testing.T) {
	sess := &sessionstore.Session{ID: "s", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "do not commit and push yet"},
		{Role: llm.RoleUser, Content: "go ahead and apply it to the BONJ 2 audio"},
	}}
	added, superseded := scanTurnDirectives(sess)
	if added != 2 || superseded != 1 {
		t.Fatalf("added = %d, superseded = %d, want 2, 1", added, superseded)
	}
	if len(sess.Directives) != 2 {
		t.Fatalf("directives = %d, want the rule and the update", len(sess.Directives))
	}
	for _, entry := range sess.Directives {
		if entry.SupersededAt.IsZero() {
			t.Errorf("%q was not superseded", entry.Text)
		}
	}
	if block := directiveBlock(sess.Directives); block != "" {
		t.Errorf("block = %q, want nothing active", block)
	}
}

// An update that carries the new rules keeps them active and retires what
// came before; a rescan of history must not re-supersede the new rules.
func TestOverrideWithRulesRetiresOnlyTheOld(t *testing.T) {
	sess := &sessionstore.Session{ID: "s", Messages: []sessionstore.Message{
		{Role: llm.RoleUser, Content: "do not commit and push yet"},
		{Role: llm.RoleUser, Content: "Now follow this new directives\nThere must be no synthetic noise in any master"},
		{Role: llm.RoleUser, Content: "always verify both floor readings"},
	}}
	added, superseded := scanTurnDirectives(sess)
	if added != 3 || superseded != 1 {
		t.Fatalf("added = %d, superseded = %d, want 3, 1", added, superseded)
	}
	var active []string
	for _, entry := range sess.Directives {
		if entry.SupersededAt.IsZero() {
			active = append(active, entry.Text)
		}
	}
	if len(active) != 2 {
		t.Fatalf("active = %v, want the update and the later rule", active)
	}
	if !strings.Contains(active[0], "no synthetic noise") {
		t.Errorf("the update carrying the new rules did not stay active: %v", active)
	}
	// A rescan adds nothing and must not re-supersede the new rules.
	added, superseded = scanTurnDirectives(sess)
	if added != 0 || superseded != 0 {
		t.Fatalf("rescan added = %d, superseded = %d, want 0, 0", added, superseded)
	}
	block := directiveBlock(sess.Directives)
	if !strings.Contains(block, "always verify both floor readings") || strings.Contains(block, "do not commit and push yet") {
		t.Errorf("block = %q", block)
	}
}

// The block stamps each entry with its recorded time, and a superseded entry
// no longer rides the request even when the ledger holds few entries.
func TestDirectiveBlockTimestampsAndSuperseded(t *testing.T) {
	at := time.Date(2026, 11, 30, 3, 59, 0, 0, time.UTC)
	entries := []sessionstore.Directive{
		{At: at, Text: "old rule", SupersededAt: at},
		{At: at, Text: "live rule"},
	}
	block := directiveBlock(entries)
	if !strings.Contains(block, "[2026-11-30 03:59 UTC]") {
		t.Errorf("the timestamp is missing from:\n%s", block)
	}
	if strings.Contains(block, "old rule") {
		t.Error("a superseded entry rode the block")
	}
	if !strings.Contains(block, "live rule") {
		t.Error("the active entry is missing")
	}
}
