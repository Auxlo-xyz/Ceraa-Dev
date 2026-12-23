package coordinator

import (
	"strings"
	"testing"

	"ceraa/internal/config"
	"ceraa/internal/contextpack"
)

// An undetermined claim renders as undetermined with both versions in
// the related-memory block, never as one settled fact.
func TestMemoryBlockUndeterminedClaim(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	m.claimMatchFn = func(path string, q config.MemoryQuery) []config.ClaimMatch {
		return []config.ClaimMatch{{
			Claim: config.Claim{
				ID: "clm_1", Type: config.ClaimProfile,
				Text:      "The company legal name is Acme Studio Limited.",
				Conflicts: []string{"clm_2: The company legal name is Acme Studio LLC."},
			},
			Undetermined: true,
		}}
	}
	block := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "company legal name", CurrentSession: "s1"})
	if !strings.Contains(block, "This is not settled yet") || !strings.Contains(block, "Limited") || !strings.Contains(block, "LLC") {
		t.Fatalf("unsettled claim not rendered with both versions: %q", block)
	}
	if strings.Contains(block, "UNDETERMINED") || strings.Contains(block, "clm_") {
		t.Fatalf("record shape leaked into block: %q", block)
	}
}

// Matched pack sections ride once per compaction epoch, then stay out.
func TestPackBlockDedupsWithinEpoch(t *testing.T) {
	m := newMemoryMatcher()
	calls := 0
	m.packMatchFn = func(query, runScope string, capChars int) contextpack.MatchResult {
		calls++
		if capChars != contextPackBudgetChars {
			t.Errorf("cap = %d, want %d", capChars, contextPackBudgetChars)
		}
		return contextpack.MatchResult{
			Block:    "<context-pack>\nBackground about the business that fits this message.\n- Clients: Northwind\n</context-pack>",
			Sections: []contextpack.MatchedSection{{PackID: "acme", Kind: "clients", Title: "Clients"}},
		}
	}
	q := config.MemoryQuery{Primary: "Northwind report", PrivacyScope: "owner"}
	if got := m.packBlockFor(q); !strings.Contains(got, "<context-pack>") {
		t.Fatalf("first pack block missing: %q", got)
	}
	if got := m.packBlockFor(q); got != "" {
		t.Fatalf("pack section repeated within epoch: %q", got)
	}
	if calls != 2 {
		t.Fatalf("match calls = %d", calls)
	}
}
