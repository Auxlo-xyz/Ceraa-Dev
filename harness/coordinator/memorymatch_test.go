package coordinator

import (
	"strings"
	"testing"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/memeval"
	"ceraa/internal/config"
)

func TestMemoryBlockDedupsWithinCompactionEpoch(t *testing.T) {
	dir := t.TempDir()
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 3, At: time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC), Memory: "s"}, Score: 2, Topic: "streamleap cutover"},
		}
	}
	q := config.MemoryQuery{Primary: "what about the cutover", CurrentSession: "sess-1"}
	first := m.blockFor(dir, q)
	if !strings.Contains(first, "<related-memory>") || !strings.Contains(first, "Background that may help with this message:") {
		t.Fatalf("bad block: %q", first)
	}
	if !strings.Contains(first, "- streamleap cutover. (From an earlier conversation on 2026-11-18; session tg-a.)") {
		t.Fatalf("missing topic line: %q", first)
	}
	if strings.Contains(first, "selected for this message") || strings.Contains(first, "matched:") {
		t.Fatalf("record shape leaked into block: %q", first)
	}
	if sID, _, hasEntry, ok := compaction.RecallSuggestion("sess-1"); !ok || sID != "tg-a" || hasEntry {
		t.Fatalf("block with no entry did not suggest the session list: %q %v %v", sID, hasEntry, ok)
	}
	if _, _, _, ok := compaction.RecallSuggestion("sess-2"); ok {
		t.Fatal("another session can read this session's recall suggestion")
	}
	// Within one compaction epoch the entry never repeats, however many turns
	// pass: a session can run for days, so a fixed cooldown would recycle it.
	for i := 0; i < 3*memoryCooldownTurns; i++ {
		if got := m.blockFor(dir, config.MemoryQuery{Primary: "similar again", CurrentSession: "sess-1"}); got != "" {
			t.Fatalf("repeat surfaced within the epoch: %q", got)
		}
	}
	// A compaction folds the earlier block away, so the next epoch may name
	// the same entry again.
	compaction.RecordMemoryEpoch(dir, "sess-1", 9)
	if got := m.blockFor(dir, config.MemoryQuery{Primary: "after the compaction", CurrentSession: "sess-1"}); got == "" {
		t.Fatal("the memory never surfaced after a compaction")
	}
}

func TestMemoryBlockPluralAndCap(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "one"}, Score: 3, Topic: "one"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 2, Memory: "two"}, Score: 2, Topic: "two"},
			{Doc: config.MemoryDoc{SessionID: "tg-c", Seq: 3, Memory: "three"}, Score: 1, Topic: "three"},
		}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "anything"})
	if !strings.Contains(got, "Background that may help with this message:") || strings.Contains(got, "(3)") {
		t.Fatalf("bad plural block: %q", got)
	}
	if strings.Count(got, "\n- ") != 3 {
		t.Fatalf("expected three topic lines: %q", got)
	}
}

func TestMemoryBlockSilentWithoutMatches(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	if got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "anything"}); got != "" {
		t.Fatalf("expected silence, got %q", got)
	}
}

func TestMemoryBlockIncludesEntryIndexWhenSet(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{
				Doc: config.MemoryDoc{
					SessionID:  "tg-a",
					Seq:        7,
					EntryIndex: 2,
					HasEntry:   true,
					At:         time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC),
					Memory:     "s",
				},
				Score: 2,
				Topic: "streamleap cutover",
			},
		}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "streamleap cutover"})
	if !strings.Contains(got, "- streamleap cutover. (From an earlier conversation on 2026-11-18; session tg-a, entry 2.)") {
		t.Fatalf("expected entry index in block line: %q", got)
	}
}

func TestMemoryBlockIncludesNotesAndDedupes(t *testing.T) {
	m := newMemoryMatcher()
	m.notesDir = t.TempDir()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	m.noteMatchFn = func(dir string, q config.MemoryQuery) []config.NoteMatch {
		return []config.NoteMatch{
			{
				Note: config.NoteDoc{
					Slug:      "streamleap",
					Path:      "/workspace/ceraa/notes/streamleap.md",
					UpdatedAt: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
				},
				Score: 2.5,
				Topic: "Run bun install inside workers/api before npx wrangler deploy",
			},
		}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "wrangler deploy"})
	if !strings.Contains(got, "Background that may help with this message:") {
		t.Fatalf("unexpected note-only header: %q", got)
	}
	if !strings.Contains(got, "- Run bun install inside workers/api before npx wrangler deploy. (From a note dated 2026-11-29: /workspace/ceraa/notes/streamleap.md.)") {
		t.Fatalf("missing note line: %q", got)
	}
	if repeat := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "wrangler deploy again"}); repeat != "" {
		t.Fatalf("expected cooldown to suppress note repeat, got %q", repeat)
	}
}

func TestMemoryBlockCombinesSessionAndNoteMatches(t *testing.T) {
	m := newMemoryMatcher()
	m.notesDir = t.TempDir()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-1", Seq: 1, At: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)}, Score: 2, Topic: "cutover check"},
			{Doc: config.MemoryDoc{SessionID: "tg-2", Seq: 2}, Score: 1.5, Topic: "second"},
			{Doc: config.MemoryDoc{SessionID: "tg-3", Seq: 3}, Score: 1.0, Topic: "third"},
		}
	}
	m.noteMatchFn = func(dir string, q config.MemoryQuery) []config.NoteMatch {
		return []config.NoteMatch{
			{Note: config.NoteDoc{Slug: "ceraa", Path: "/workspace/ceraa/notes/ceraa.md"}, Score: 3, Topic: "Use go test ./..."},
		}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "cutover test"})
	if !strings.Contains(got, "Background that may help with this message:") {
		t.Fatalf("unexpected combined header: %q", got)
	}
	if strings.Contains(got, "tg-3") {
		t.Fatalf("combined cap failed to bound session lines alongside notes: %q", got)
	}
}

func TestMemoryBlockDedupsIdenticalLinesAndNamesTheTopMatch(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 3, EntryIndex: 0, HasEntry: true, At: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), Memory: "s"}, Score: 2, Topic: "streamleap cutover"},
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 4, EntryIndex: 1, HasEntry: true, At: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), Memory: "s"}, Score: 1.5, Topic: "streamleap cutover"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 5}, Score: 1, Topic: "second"},
		}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-owner"})
	if strings.Count(got, "streamleap cutover") != 1 {
		t.Fatalf("identical (session, topic) lines were not deduplicated: %q", got)
	}
	if strings.Count(got, "\n- ") != 2 {
		t.Fatalf("deduplicated lines wrong: %q", got)
	}
	if !strings.Contains(got, "- streamleap cutover. (From an earlier conversation on 2026-11-28; session tg-a, entry 0.)") {
		t.Fatalf("top match line missing or mislabeled: %q", got)
	}
	session, entry, hasEntry, ok := compaction.RecallSuggestion("sess-owner")
	if !ok || session != "tg-a" || !hasEntry || entry != 0 {
		t.Fatalf("unexpected suggestion: %q %d %v %v", session, entry, hasEntry, ok)
	}
	if _, _, _, ok := compaction.RecallSuggestion("sess-other"); ok {
		t.Fatal("another session can read this session's recall suggestion")
	}
}

func TestMemoryBlockOnlyCoolsDownWhatItShows(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "one"}, Score: 3, Topic: "one"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 2, Memory: "two"}, Score: 2, Topic: "two"},
			{Doc: config.MemoryDoc{SessionID: "tg-c", Seq: 3, Memory: "three"}, Score: 1, Topic: "three"},
		}
	}
	m.noteMatchFn = func(dir string, q config.MemoryQuery) []config.NoteMatch {
		return []config.NoteMatch{{Note: config.NoteDoc{Slug: "n", Path: "n.md"}, Score: 1, Topic: "note"}}
	}
	first := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "anything"})
	if strings.Contains(first, "session tg-c") {
		t.Fatalf("the cap must drop the third memory: %q", first)
	}
	second := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "anything"})
	if !strings.Contains(second, "session tg-c") {
		t.Fatalf("a memory the cap dropped was never shown and must not cool down: %q", second)
	}
}

func TestMemoryBlockCooldownSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	match := func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "s"}, Score: 2, Topic: "streamleap"}}
	}
	first := newMemoryMatcher()
	first.matchFn = match
	if got := first.blockFor(dir, config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}); got == "" {
		t.Fatal("expected the first block")
	}
	second := newMemoryMatcher()
	second.matchFn = match
	if got := second.blockFor(dir, config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}); got != "" {
		t.Fatalf("the cooldown must survive a restart, got %q", got)
	}
}

// Suppression is presence within an epoch, so empty turns neither burn it
// down nor resurrect it on restart; only a compaction resets it.
func TestMemoryBlockSuppressionSurvivesRestartUntilCompaction(t *testing.T) {
	dir := t.TempDir()
	match := func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: "s"}, Score: 2, Topic: "streamleap"}}
	}
	q := config.MemoryQuery{Primary: "cutover", CurrentSession: "sess-1"}
	first := newMemoryMatcher()
	first.matchFn = match
	if got := first.blockFor(dir, q); got == "" {
		t.Fatal("expected the first block")
	}
	second := newMemoryMatcher()
	second.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	for i := 0; i < memoryCooldownTurns+1; i++ {
		if got := second.blockFor(dir, config.MemoryQuery{Primary: "unrelated", CurrentSession: "sess-1"}); got != "" {
			t.Fatalf("empty turn produced a block: %q", got)
		}
	}
	third := newMemoryMatcher()
	third.matchFn = match
	if got := third.blockFor(dir, q); got != "" {
		t.Fatalf("suppression must survive a restart within the epoch, got %q", got)
	}
	compaction.RecordMemoryEpoch(dir, "sess-1", 4)
	fourth := newMemoryMatcher()
	fourth.matchFn = match
	if got := fourth.blockFor(dir, q); got == "" {
		t.Fatal("the memory never surfaced after the epoch advanced")
	}
}

func TestMemoryBlockDropsMatchedTermsAndInlinesTopSnippet(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{{
			Doc:     config.MemoryDoc{SessionID: "tg-a", Seq: 3, HasEntry: true, EntryIndex: 2, Memory: "streamleap cutover plan: move billing first"},
			Score:   2,
			Topic:   "streamleap cutover plan",
			Terms:   []string{"streamleap", "cutover"},
			Snippet: "streamleap cutover plan: move billing first",
		}}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "streamleap cutover"})
	if strings.Contains(got, "matched:") {
		t.Fatalf("block leaked matched terms: %q", got)
	}
	if !strings.Contains(got, "\n  > streamleap cutover plan: move billing first") {
		t.Fatalf("block did not inline the top snippet: %q", got)
	}
}

func TestMemoryBlockFeedsUsageIntoMatch(t *testing.T) {
	dir := t.TempDir()
	// tg-a was injected three times and never opened: the ledger must ride
	// the query so the index can weight it before its cap.
	compaction.SaveUsage(dir, map[string]memeval.Usage{"tg-a/3/2": {Injected: 3}})
	m := newMemoryMatcher()
	var got config.MemoryQuery
	m.matchFn = func(d string, q config.MemoryQuery) []config.MemoryMatch { got = q; return nil }
	m.blockFor(dir, config.MemoryQuery{Primary: "anything"})
	if got.Usage["tg-a/3/2"].Injected != 3 {
		t.Fatalf("usage did not reach the matcher: %v", got.Usage)
	}
}

func TestMemoryBlockClaimsAndBudget(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch { return nil }
	m.claimMatchFn = func(path string, q config.MemoryQuery) []config.ClaimMatch {
		return []config.ClaimMatch{
			{Claim: config.Claim{ID: "clm_1", Type: config.ClaimPreference, Text: "User does not want em dashes used.", Status: config.ClaimActive}, Score: 3, Terms: []string{"dashes"}},
		}
	}
	got, meta := m.blockForWithMeta(t.TempDir(), config.MemoryQuery{Primary: "no em dashes", CurrentSession: "sess-1"})
	if !strings.Contains(got, "- User does not want em dashes used.") || strings.Contains(got, "clm_1") || strings.Contains(got, "(preference)") {
		t.Fatalf("claim block wrong: %q", got)
	}
	// The claim id and type ride out of band for shadow
	// classification, not in the model-facing text.
	if len(meta) != 1 || meta[0].ID != "clm_1" || meta[0].Kind != "preference" || meta[0].Status != "active" {
		t.Fatalf("claim meta wrong: %+v", meta)
	}
	if repeat := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "em dashes again", CurrentSession: "sess-1"}); repeat != "" {
		t.Fatalf("claim repeated within epoch: %q", repeat)
	}
}

func TestMemoryBlockAggregateBudget(t *testing.T) {
	m := newMemoryMatcher()
	long := strings.Repeat("word ", 120)
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Memory: long}, Score: 3, Topic: long, Snippet: long},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 2, Memory: long}, Score: 2, Topic: long},
			{Doc: config.MemoryDoc{SessionID: "tg-c", Seq: 3, Memory: long}, Score: 1, Topic: long},
		}
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "anything"})
	if len(got) > relatedMemoryBudgetChars+200 {
		t.Fatalf("block over aggregate budget: %d chars", len(got))
	}
}

// A fresh session gets yesterday's extracted decision only when the
// message actually matches it, inside the same aggregate budget, and
// gets silence when it does not. This is the cross-day contract.
func TestCrossSessionDecisionSurfacesOnlyOnMatch(t *testing.T) {
	dir := t.TempDir()
	claimsFile := dir + "/claims.jsonl"
	if _, _, err := config.AddClaim(claimsFile, config.Claim{
		Type: config.ClaimDecision, Text: "The streamleap cutover uses the blue relay.",
		SessionID: "ses-yesterday", Source: "extractor", Confidence: "high",
		Triggers: []string{"streamleap", "cutover", "relay"},
	}); err != nil {
		t.Fatal(err)
	}
	m := newMemoryMatcher()
	m.claimsFile = claimsFile
	m.matchFn = func(string, config.MemoryQuery) []config.MemoryMatch { return nil }
	if got := m.blockFor(dir, config.MemoryQuery{Primary: "what is for lunch", CurrentSession: "ses-today"}); got != "" {
		t.Fatalf("unrelated message surfaced a claim: %q", got)
	}
	got := m.blockFor(dir, config.MemoryQuery{Primary: "streamleap cutover relay plan", CurrentSession: "ses-today"})
	if !strings.Contains(got, "blue relay") {
		t.Fatalf("yesterday decision missing from fresh session block: %q", got)
	}
	if len(got) > relatedMemoryBudgetChars+200 {
		t.Fatalf("block over aggregate budget: %d chars", len(got))
	}
}

func TestMemoryBlockSmallTierCapsInjection(t *testing.T) {
	m := newMemoryMatcher()
	m.budgets = config.BudgetsForTier(config.TierSmall)
	m.matchFn = func(dir string, q config.MemoryQuery) []config.MemoryMatch {
		if q.MaxMatches != 2 {
			t.Errorf("small tier MaxMatches = %d, want 2", q.MaxMatches)
		}
		var out []config.MemoryMatch
		for i := 0; i < 5; i++ {
			out = append(out, config.MemoryMatch{Doc: config.MemoryDoc{SessionID: "tg-x", Seq: i, Memory: "m"}, Score: float64(5 - i), Topic: strings.Repeat("relevant topic ", 30)})
		}
		return out
	}
	got := m.blockFor(t.TempDir(), config.MemoryQuery{Primary: "anything"})
	if len(got) > config.BudgetsForTier(config.TierSmall).RelatedChars+200 {
		t.Fatalf("small tier block over budget: %d chars", len(got))
	}
	if strings.Contains(got, "use recall") || strings.Contains(got, "recommend") {
		t.Fatalf("block must not ask model to evaluate: %q", got)
	}
}
