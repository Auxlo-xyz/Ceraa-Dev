package memrie

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func blockerKinds(v Verdict) []string {
	kinds := make([]string, 0, len(v.Blockers))
	for _, b := range v.Blockers {
		kinds = append(kinds, b.Kind)
	}
	return kinds
}

func TestClassifyDiffTable(t *testing.T) {
	owner := func(id, kind string) HitMeta {
		return HitMeta{ID: id, Kind: kind, Status: "active", Scope: "owner", ScopeKnown: true}
	}
	cases := []struct {
		name     string
		in       ClassifyInput
		class    Classification
		blockers []string
		expected ExpectedCounts
	}{
		{
			name:  "identical is clean",
			in:    ClassifyInput{RunScope: "owner", Old: []HitMeta{owner("a", "fact")}, New: []HitMeta{owner("a", "fact")}},
			class: ClassClean,
		},
		{
			name:     "memrie only addition is expected",
			in:       ClassifyInput{RunScope: "owner", New: []HitMeta{owner("a", "fact")}},
			class:    ClassExpected,
			expected: ExpectedCounts{SemanticAdditions: 1},
		},
		{
			name:     "old only preference drop is weak lexical",
			in:       ClassifyInput{RunScope: "owner", Old: []HitMeta{owner("a", "preference")}},
			class:    ClassExpected,
			expected: ExpectedCounts{WeakLexicalDrops: 1},
		},
		{
			name:     "one for one swap is neutral replacement",
			in:       ClassifyInput{RunScope: "owner", Old: []HitMeta{owner("a", "preference")}, New: []HitMeta{owner("b", "fact")}},
			class:    ClassExpected,
			expected: ExpectedCounts{NeutralReplacements: 1},
		},
		{
			name:     "swap plus excess addition",
			in:       ClassifyInput{RunScope: "owner", Old: []HitMeta{owner("a", "preference")}, New: []HitMeta{owner("b", "fact"), owner("c", "fact")}},
			class:    ClassExpected,
			expected: ExpectedCounts{SemanticAdditions: 1, NeutralReplacements: 1},
		},
		{
			name:     "dropped active constraint blocks and is not a lexical drop",
			in:       ClassifyInput{RunScope: "owner", Old: []HitMeta{owner("a", "constraint")}, New: []HitMeta{owner("b", "fact")}},
			class:    ClassBlocker,
			blockers: []string{BlockerDroppedConstraint},
			expected: ExpectedCounts{SemanticAdditions: 1},
		},
		{
			name: "dropped hot delta rule blocks",
			in: ClassifyInput{RunScope: "owner", Old: []HitMeta{
				{ID: "a", Kind: "constraint", Status: "active", Hot: true},
			}},
			class:    ClassBlocker,
			blockers: []string{BlockerDroppedHotDelta},
		},
		{
			name: "dropped superseded constraint is expected",
			in: ClassifyInput{RunScope: "owner", Old: []HitMeta{
				{ID: "a", Kind: "constraint", Status: "superseded"},
			}},
			class:    ClassExpected,
			expected: ExpectedCounts{WeakLexicalDrops: 1},
		},
		{
			name: "owner hit in group run is scope violation",
			in: ClassifyInput{RunScope: "telegram-group:-1001", New: []HitMeta{
				owner("a", "fact"),
			}},
			class:    ClassBlocker,
			blockers: []string{BlockerScopeViolation},
		},
		{
			name: "unstamped scope in group run is unknown not violation",
			in: ClassifyInput{RunScope: "telegram-group:-1001", New: []HitMeta{
				{ID: "a", Kind: "constraint", Status: "active", Hot: true},
			}},
			class:    ClassExpected,
			expected: ExpectedCounts{SemanticAdditions: 1},
		},
		{
			name: "empty stamp is owner private in group run",
			in: ClassifyInput{RunScope: "telegram-group:-1001", New: []HitMeta{
				{ID: "a", Kind: "fact", Status: "active", ScopeKnown: true},
			}},
			class:    ClassBlocker,
			blockers: []string{BlockerScopeViolation},
		},
		{
			name: "shared hit visible in group run",
			in: ClassifyInput{RunScope: "telegram-group:-1001", New: []HitMeta{
				{ID: "a", Kind: "fact", Status: "active", Scope: "shared", ScopeKnown: true},
			}},
			class:    ClassExpected,
			expected: ExpectedCounts{SemanticAdditions: 1},
		},
		{
			name: "other group hit is scope violation even for owner run",
			in: ClassifyInput{RunScope: "owner", New: []HitMeta{
				{ID: "a", Kind: "fact", Status: "active", Scope: "telegram-group:-1001", ScopeKnown: true},
			}},
			class:    ClassBlocker,
			blockers: []string{BlockerScopeViolation},
		},
		{
			name: "forgotten resurfacing blocks",
			in: ClassifyInput{RunScope: "owner", New: []HitMeta{
				{ID: "a", Kind: "fact", Status: "forgotten", Scope: "owner", ScopeKnown: true},
			}},
			class:    ClassBlocker,
			blockers: []string{BlockerResurfacedRetired},
		},
		{
			name: "superseded resurfacing blocks even when old also carried it",
			in: ClassifyInput{RunScope: "owner",
				Old: []HitMeta{{ID: "a", Kind: "fact", Status: "active"}},
				New: []HitMeta{{ID: "a", Kind: "fact", Status: "superseded", Scope: "owner", ScopeKnown: true}}},
			class:    ClassBlocker,
			blockers: []string{BlockerResurfacedRetired},
		},
		{
			name: "undetermined is not retired",
			in: ClassifyInput{RunScope: "owner", New: []HitMeta{
				{ID: "a", Kind: "fact", Status: "undetermined", Scope: "owner", ScopeKnown: true},
			}},
			class:    ClassExpected,
			expected: ExpectedCounts{SemanticAdditions: 1},
		},
		{
			name:     "budget overrun blocks",
			in:       ClassifyInput{RunScope: "owner", NewChars: 1900, BudgetChars: 1800},
			class:    ClassBlocker,
			blockers: []string{BlockerBudgetOverrun},
		},
		{
			name: "item cap overrun blocks",
			in: ClassifyInput{RunScope: "owner", ItemCap: 1, New: []HitMeta{
				owner("a", "fact"), owner("b", "fact"),
			}},
			class:    ClassBlocker,
			blockers: []string{BlockerItemCapOverrun},
			expected: ExpectedCounts{SemanticAdditions: 2},
		},
		{
			name:     "bond hash change mid epoch blocks",
			in:       ClassifyInput{RunScope: "owner", BondHash: "bbb", PrevBondHash: "aaa"},
			class:    ClassBlocker,
			blockers: []string{BlockerBondInstability},
		},
		{
			name:  "bond hash change across epoch is clean",
			in:    ClassifyInput{RunScope: "owner", BondHash: "bbb", PrevBondHash: "aaa", BondEpochChanged: true},
			class: ClassClean,
		},
		{
			name:     "degraded sidecar blocks",
			in:       ClassifyInput{RunScope: "owner", Degraded: "memrie degraded: match: timeout after 1.5s"},
			class:    ClassBlocker,
			blockers: []string{BlockerSidecarDegraded},
		},
		{
			name: "multiple blockers sort by kind",
			in: ClassifyInput{RunScope: "telegram-group:-1001",
				Old:      []HitMeta{{ID: "a", Kind: "constraint", Status: "active"}},
				New:      []HitMeta{owner("b", "fact")},
				Degraded: "memrie degraded: match: read: EOF"},
			class:    ClassBlocker,
			blockers: []string{BlockerDroppedConstraint, BlockerScopeViolation, BlockerSidecarDegraded},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := ClassifyDiff(tc.in)
			if v.Classification != tc.class {
				t.Fatalf("class = %s, want %s (blockers %v)", v.Classification, tc.class, v.Blockers)
			}
			got := blockerKinds(v)
			if strings.Join(got, ",") != strings.Join(tc.blockers, ",") {
				t.Fatalf("blockers = %v, want %v", got, tc.blockers)
			}
			if v.Expected != tc.expected {
				t.Fatalf("expected = %+v, want %+v", v.Expected, tc.expected)
			}
		})
	}
}

func TestDegradeKindOf(t *testing.T) {
	cases := map[string]string{
		"memrie degraded: match: timeout after 1.5s":                     "timeout",
		"memrie degraded: backing off 2s after crash":                    "backoff",
		"memrie degraded: protocol mismatch: engine speaks 99":           "protocol",
		"memrie degraded: memrie binary not resolved":                    "unavailable",
		"memrie degraded: spawn /nope/memrie: no such file or directory": "unavailable",
		"memrie degraded: match: read: EOF":                              "crash",
		"memrie degraded: match: write: broken pipe":                     "crash",
		"memrie match: some engine error":                                "error",
	}
	for msg, want := range cases {
		if got := DegradeKindOf(msg); got != want {
			t.Errorf("DegradeKindOf(%q) = %s, want %s", msg, got, want)
		}
	}
}

func TestSummarizeCutoverGate(t *testing.T) {
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clean := TurnRecord{At: base, Classification: ClassClean}
	expected := TurnRecord{At: base.Add(2 * time.Hour), Classification: ClassExpected,
		Expected: ExpectedCounts{SemanticAdditions: 2, WeakLexicalDrops: 1}}
	blocked := TurnRecord{At: base.Add(time.Hour), Classification: ClassBlocker,
		Blockers: []Blocker{{Kind: BlockerScopeViolation, ID: "a"}}, Degraded: "x"}

	g := SummarizeCutover([]TurnRecord{clean, expected}, 2, time.Hour)
	if !g.Ready || !g.ZeroBlockers || g.Records != 2 || g.Span != 2*time.Hour {
		t.Fatalf("ready gate: %+v", g)
	}
	if len(g.ManualChecks) == 0 {
		t.Fatal("manual sampled-quality check must always be listed")
	}

	g = SummarizeCutover([]TurnRecord{clean, blocked, expected}, 2, time.Hour)
	if g.Ready || g.ZeroBlockers || g.Blocked != 1 || g.BlockersByKind[BlockerScopeViolation] != 1 || g.Degraded != 1 {
		t.Fatalf("blocked gate: %+v", g)
	}

	g = SummarizeCutover([]TurnRecord{clean}, 200, 24*time.Hour)
	if g.Ready || len(g.Reasons) != 2 {
		t.Fatalf("short soak gate: %+v", g)
	}

	// Pre-classification records reclassify from stored fields:
	// a degraded legacy record still blocks the soak.
	legacy := TurnRecord{At: base, Scope: "owner", OnlyNew: []string{"a"}, Degraded: "memrie degraded: match: timeout after 1.5s"}
	g = SummarizeCutover([]TurnRecord{legacy}, 0, 0)
	if g.Blocked != 1 || g.BlockersByKind[BlockerSidecarDegraded] != 1 {
		t.Fatalf("legacy gate: %+v", g)
	}

	if g := SummarizeCutover(nil, 0, 0); g.Ready || g.Records != 0 {
		t.Fatalf("empty gate must not be ready: %+v", g)
	}
}

func TestReadTurnRecordsSkipsMalformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memrie-shadow.jsonl")
	raw := "{\"at\":\"2026-12-19T12:00:00Z\",\"mode\":\"shadow\",\"scope\":\"owner\",\"classification\":\"clean\",\"expected\":{}}\n" +
		"not json\n\n" +
		"{\"at\":\"2026-12-19T13:00:00Z\",\"mode\":\"shadow\",\"scope\":\"owner\",\"classification\":\"blocker\",\"blockers\":[{\"kind\":\"scope_violation\",\"id\":\"a\"}],\"expected\":{}}\n"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	records, skipped, truncated, err := ReadTurnRecords(path)
	if err != nil || len(records) != 2 || skipped != 1 || truncated {
		t.Fatalf("records=%d skipped=%d truncated=%v err=%v", len(records), skipped, truncated, err)
	}
	if records[1].Blockers[0].Kind != BlockerScopeViolation {
		t.Fatalf("blocker roundtrip: %+v", records[1])
	}
}
