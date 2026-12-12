package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func memoryDoc(id string, seq int, memory string) MemoryDoc {
	return MemoryDoc{SessionID: id, Seq: seq, At: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC), Memory: memory}
}

func TestMemoryMatchRanksTheRightSummary(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "Planned the og3.6 streamleap cutover: new provider config, fallback ordering, and the swap plan."),
		memoryDoc("tg-b", 2, "Rebuilt the bot after the sandbox recycle: watchdog restart, pid checks, and the poller fix."),
		memoryDoc("tg-c", 3, "Discussed the audiobook noise floor targets and the easy mode then aggressive mode detector order."),
	}
	ix := BuildMemoryIndex(docs)
	matches := ix.Match(MemoryQuery{Primary: "what did we decide about the streamleap cutover"})
	if len(matches) == 0 {
		t.Fatal("expected a match")
	}
	if matches[0].Doc.SessionID != "tg-a" {
		t.Fatalf("wrong top match: %s", matches[0].Doc.SessionID)
	}
}

func TestMemoryMatchStaysSilentWhenNothingFits(t *testing.T) {
	ix := BuildMemoryIndex([]MemoryDoc{
		memoryDoc("tg-a", 1, "Rebuilt the bot after the sandbox recycle: watchdog restart and pid checks."),
	})
	if got := ix.Match(MemoryQuery{Primary: "what is the weather tomorrow"}); len(got) != 0 {
		t.Fatalf("expected silence, got %d matches", len(got))
	}
}

func TestMemoryMatchSingleSharedTermIsNotAMemory(t *testing.T) {
	ix := BuildMemoryIndex([]MemoryDoc{
		memoryDoc("tg-a", 1, "The kern deploy plan and its build steps."),
	})
	if got := ix.Match(MemoryQuery{Primary: "kern"}); len(got) != 0 {
		t.Fatalf("a single shared word in a tiny corpus must not surface a memory, got %d", len(got))
	}
}

func TestMemoryMatchSingleRareTermSurfaces(t *testing.T) {
	docs := []MemoryDoc{}
	for i := 0; i < 12; i++ {
		docs = append(docs, memoryDoc(fmt.Sprintf("s%d", i), i, "routine filler about deploys and builds and checks and notes"))
	}
	docs = append(docs, memoryDoc("tg-rare", 99, "zorb pipeline audit notes and routine filler"))
	ix := BuildMemoryIndex(docs)
	got := ix.Match(MemoryQuery{Primary: "zorb"})
	if len(got) == 0 || got[0].Doc.SessionID != "tg-rare" {
		t.Fatalf("a lone rare identifier must surface its memory: %+v", got)
	}
}

func TestMemoryMatchSingleSynonymHitStaysGated(t *testing.T) {
	docs := []MemoryDoc{}
	for i := 0; i < 12; i++ {
		docs = append(docs, memoryDoc(fmt.Sprintf("s%d", i), i, "routine filler about deploys and builds and checks and notes"))
	}
	// The only hit the corpus offers for "check" is a synonym at the
	// reduced sibling weight; a lone soft hit is never a memory.
	docs = append(docs, memoryDoc("tg-audit", 99, "an audit of the retention policy"))
	ix := BuildMemoryIndex(docs)
	if got := ix.Match(MemoryQuery{Primary: "check"}); len(got) != 0 {
		t.Fatalf("a lone synonym hit must stay silent: %+v", got)
	}
}

func TestMemoryMatchFillerVerbsAreStopwords(t *testing.T) {
	if toks := tokenizeText("try do just now run"); len(toks) != 0 {
		t.Fatalf("filler prompt verbs must be stopwords, got %v", toks)
	}
}

func TestMemoryMatchFollowUpRidesContext(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "Master BONJ 2 audio mastering session: loudness targets and the mastering chain order."),
		memoryDoc("tg-b", 2, "A storage layer retention policy discussion."),
	}
	for i := 0; i < 10; i++ {
		docs = append(docs, memoryDoc(fmt.Sprintf("f%d", i), i, "routine notes about deploys builds and notes"))
	}
	ix := BuildMemoryIndex(docs)
	if got := ix.Match(MemoryQuery{Primary: "human check"}); len(got) != 0 {
		t.Fatalf("the bare follow-up must stay silent: %+v", got)
	}
	got := ix.Match(MemoryQuery{Primary: "human check", Secondary: "Master BONJ 2 audio", CurrentSession: "tg-a"})
	if len(got) == 0 || got[0].Doc.SessionID != "tg-a" {
		t.Fatalf("session context must carry the short follow-up: %+v", got)
	}
}

func TestMemoryMatchDiscardedFieldCountsLower(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "Planned the og3.6 streamleap cutover."),
		memoryDoc("tg-b", 2, "Routine notes about deploys and builds."),
	}
	docs[1].Discarded = "user asked about the streamleap cutover files"
	ix := BuildMemoryIndex(docs)
	got := ix.Match(MemoryQuery{Primary: "streamleap cutover"})
	if len(got) != 2 || got[0].Doc.SessionID != "tg-a" {
		t.Fatalf("the memory field must outrank the discarded extract: %+v", got)
	}
}

func TestMemoryMatchCapsTheList(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "deploy release steps for the web tier with extra words alpha"),
		memoryDoc("tg-b", 2, "deploy release steps for the cli tier with extra words beta"),
		memoryDoc("tg-c", 3, "deploy release steps for the bot tier with extra words gamma"),
		memoryDoc("tg-d", 4, "deploy release steps for the docs tier with extra words delta"),
	}
	ix := BuildMemoryIndex(docs)
	got := ix.Match(MemoryQuery{Primary: "deploy release walkthrough"})
	if len(got) != maxMemoryMatches {
		t.Fatalf("expected %d matches, got %d", maxMemoryMatches, len(got))
	}
}

func TestMemoryMatchCapsPerSession(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "deploy release steps for the web tier with extra words alpha"),
		memoryDoc("tg-a", 2, "deploy release steps for the cli tier with extra words beta"),
		memoryDoc("tg-a", 3, "deploy release steps for the bot tier with extra words gamma"),
		memoryDoc("tg-b", 4, "deploy release steps for the docs tier with extra words delta"),
	}
	ix := BuildMemoryIndex(docs)
	got := ix.Match(MemoryQuery{Primary: "deploy release walkthrough"})
	if len(got) != maxMemoryMatches {
		t.Fatalf("expected %d matches, got %d", maxMemoryMatches, len(got))
	}
	per := map[string]int{}
	for _, m := range got {
		per[m.Doc.SessionID]++
	}
	if per["tg-a"] != 2 || per["tg-b"] != 1 {
		t.Fatalf("one session must not take every slot: %+v", per)
	}
}

func TestMemoryMatchPrefersRecentAndSameSession(t *testing.T) {
	old := MemoryDoc{SessionID: "s-old", Seq: 1, At: time.Now().Add(-60 * 24 * time.Hour), Memory: "deploy release steps for the web tier alpha"}
	recent := MemoryDoc{SessionID: "s-cur", Seq: 1, At: time.Now().Add(-time.Hour), Memory: "deploy release steps for the web tier beta"}
	ix := BuildMemoryIndex([]MemoryDoc{old, recent})
	got := ix.Match(MemoryQuery{Primary: "deploy release steps", CurrentSession: "s-cur"})
	if len(got) != 2 {
		t.Fatalf("expected both matches, got %+v", got)
	}
	if got[0].Doc.SessionID != "s-cur" {
		t.Fatalf("the recent same-session memory must outrank the stale one: %+v", got)
	}
}

func TestMemoryTopicPicksTheScoringLine(t *testing.T) {
	doc := MemoryDoc{Memory: "## Objective\nSummarize the main goal and current task.\n\n## Progress\nFinished the streamleap cutover and archived the old provider config.\n\n## Decisions\nFallback ordering stays manual."}
	weights := map[string]float64{"streamleap": 1.0, "cutover": 1.0}
	if got := memoryTopic(doc, weights); !strings.Contains(got, "streamleap cutover") {
		t.Fatalf("topic missed the scoring line: %q", got)
	}
	// No scoring terms at all falls back past the objective boilerplate.
	if got := memoryTopic(doc, map[string]float64{}); got != "Finished the streamleap cutover and archived the old provider config." {
		t.Fatalf("fallback missed ## Progress: %q", got)
	}
}

func TestMemoryTopicTruncatesAndSkipsHeadings(t *testing.T) {
	long := strings.Repeat("streamleap cutover planning notes ", 10)
	if got := memoryTopic(MemoryDoc{Memory: "# Header\n" + long}, nil); !strings.HasSuffix(got, "...") || len([]rune(got)) > memoryTopicMax+3 {
		t.Fatalf("topic not truncated: %q", got)
	}
	if got := memoryTopic(MemoryDoc{Memory: "first line\nsecond line"}, nil); got != "first line" {
		t.Fatalf("wrong topic line: %q", got)
	}
}

func TestMemoryMatchSeparatesPrimaryAndSecondaryEvidence(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("s1", 1, "ceraa workspace routine check"),
		memoryDoc("s2", 1, "ceraa workspace routine deploy"),
		memoryDoc("s3", 1, "ceraa workspace routine status"),
	}
	ix := BuildMemoryIndex(docs)
	// One common primary term ("check") + one common secondary term ("ceraa")
	// must not fake a two-term match across primary and secondary evidence.
	if got := ix.Match(MemoryQuery{Primary: "check", Secondary: "ceraa"}); len(got) != 0 {
		t.Fatalf("common primary + common secondary must stay gated: %+v", got)
	}
}

func TestMemoryMatchWorkDirBoostPrefersSameWorkspace(t *testing.T) {
	now := time.Now()
	dOther := MemoryDoc{SessionID: "s-other", Seq: 1, At: now, WorkDir: "otherproj", Memory: "streamleap cutover checklist and deploy verification"}
	dSame := MemoryDoc{SessionID: "s-same", Seq: 1, At: now, WorkDir: "ceraa", Memory: "streamleap cutover checklist and deploy verification"}
	ix := BuildMemoryIndex([]MemoryDoc{dOther, dSame})
	got := ix.Match(MemoryQuery{Primary: "streamleap cutover verification", WorkDir: "ceraa"})
	if len(got) != 2 {
		t.Fatalf("expected both docs, got %+v", got)
	}
	if got[0].Doc.SessionID != "s-same" {
		t.Fatalf("expected same-workdir doc to rank first, got %+v", got)
	}
}

func TestMemoryMatchOverflowTermsAndTrigrams(t *testing.T) {
	var extra []string
	for i := 0; i < 80; i++ {
		extra = append(extra, fmt.Sprintf("uniqueterm%02d", i))
	}
	docs := []MemoryDoc{
		memoryDoc("s-hit", 1, "alpha beta "+strings.Join(extra[:75], " ")),
		memoryDoc("s-other", 1, "routine unrelated notes"),
	}
	ix := BuildMemoryIndex(docs)
	got := ix.Match(MemoryQuery{Primary: strings.Join(extra, " ")})
	if len(got) == 0 || got[0].Doc.SessionID != "s-hit" {
		t.Fatalf("overflow query (>64 terms) failed to match: %+v", got)
	}
}

func TestMemoryMatchSecondaryOnlyQuery(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "Master BONJ 2 audio mastering session: loudness targets and the chain order."),
		memoryDoc("tg-b", 2, "A storage layer retention policy discussion."),
	}
	for i := 0; i < 10; i++ {
		docs = append(docs, memoryDoc(fmt.Sprintf("f%d", i), i, "routine notes about deploys builds and notes"))
	}
	ix := BuildMemoryIndex(docs)
	// Every term is boilerplate: the message carries no query of its own.
	if got := ix.Match(MemoryQuery{Primary: "do it now please"}); len(got) != 0 {
		t.Fatalf("a boilerplate-only message without context must stay silent: %+v", got)
	}
	// With no primary terms the context is the whole query, not a weaker
	// echo of one, so it must still carry the match.
	got := ix.Match(MemoryQuery{Primary: "do it now please", Secondary: "Master BONJ 2 audio"})
	if len(got) == 0 || got[0].Doc.SessionID != "tg-a" {
		t.Fatalf("context alone must carry a boilerplate-only message: %+v", got)
	}
}

func TestMemoryMatchSingleStrongTermSurfaces(t *testing.T) {
	var docs []MemoryDoc
	for i := 0; i < 8; i++ {
		docs = append(docs, memoryDoc(fmt.Sprintf("s%d", i), i, "routine filler about deploys and builds and checks and notes"))
	}
	docs = append(docs, memoryDoc("tg-target", 99, "zorbish pipeline audit notes and routine filler"))
	ix := BuildMemoryIndex(docs)
	// df=1 of 9 docs: idf ~1.9, under the identifier bar (2.0) but over the
	// strong-term bar, and the term's own score clears twice the floor.
	got := ix.Match(MemoryQuery{Primary: "zorbish"})
	if len(got) == 0 || got[0].Doc.SessionID != "tg-target" {
		t.Fatalf("an uncommon decisive term must surface its memory: %+v", got)
	}
	// The same word in a tiny corpus is not evidence: idf stays low there.
	tiny := BuildMemoryIndex([]MemoryDoc{memoryDoc("tg-a", 1, "The kern deploy plan and its build steps.")})
	if got := tiny.Match(MemoryQuery{Primary: "kern"}); len(got) != 0 {
		t.Fatalf("a single shared word in a tiny corpus must stay silent: %+v", got)
	}
}

func TestMatchTermsNamesTheReasonHeaviestFirst(t *testing.T) {
	weights := map[string]float64{"streamleap": 4, "cutover": 2, "billing": 1}
	got := matchTerms("the streamleap cutover moved billing first", weights, 2)
	if len(got) != 2 || got[0] != "streamleap" || got[1] != "cutover" {
		t.Fatalf("matchTerms = %v, want [streamleap cutover]", got)
	}
	if extra := matchTerms("nothing shared here", weights, 2); len(extra) != 0 {
		t.Fatalf("matchTerms invented terms: %v", extra)
	}
}

func TestMemorySnippetStartsAtTopicAndCaps(t *testing.T) {
	doc := MemoryDoc{Memory: "heading line\nstreamleap cutover plan: move billing first, then the router\nmore text"}
	got := memorySnippet(doc, "streamleap cutover plan")
	if !strings.HasPrefix(got, "streamleap cutover plan: move billing first") {
		t.Fatalf("snippet did not start at the topic line: %q", got)
	}
	long := MemoryDoc{Memory: strings.Repeat("word ", 200)}
	capped := memorySnippet(long, "")
	if r := []rune(capped); len(r) > memorySnippetMax+1 {
		t.Fatalf("snippet not capped: %d runes", len(r))
	}
}

func TestMatchAppliesUsageBeforeTheCap(t *testing.T) {
	docs := []MemoryDoc{
		{SessionID: "s1", Seq: 4, EntryIndex: 2, HasEntry: true, Memory: "streamleap cutover router billing"},
		{SessionID: "s2", Seq: 1, EntryIndex: 1, HasEntry: true, Memory: "streamleap cutover router billing"},
		{SessionID: "s3", Seq: 2, EntryIndex: 3, HasEntry: true, Memory: "streamleap cutover router billing"},
		{SessionID: "s4", Seq: 3, EntryIndex: 4, HasEntry: true, Memory: "streamleap cutover router billing"},
	}
	ix := BuildMemoryIndex(docs)
	q := MemoryQuery{Primary: "streamleap cutover router billing"}
	base := ix.Match(q)
	if len(base) != maxMemoryMatches || base[0].Doc.Seq != 4 {
		t.Fatalf("without usage the newest entry leads: %+v", base)
	}
	// The newest entry was injected three times and never opened. Before the
	// fix it kept its slot; now the weight applies before the cap and the
	// fourth entry takes it.
	q.Usage = map[string]MemoryUsage{MemoryUsageKey(docs[0]): {Injected: 3}}
	weighted := ix.Match(q)
	if len(weighted) != maxMemoryMatches {
		t.Fatalf("the cap did not refill: %+v", weighted)
	}
	for _, m := range weighted {
		if m.Doc.Seq == 4 {
			t.Fatalf("ignored entry still holds a slot: %+v", weighted)
		}
	}
	// An open lifts the demotion.
	q.Usage[OpenUsageKey("s1", 2)] = MemoryUsage{Opened: 1}
	if got := ix.Match(q); got[0].Doc.Seq != 4 {
		t.Fatalf("opened entry stayed demoted: %+v", got)
	}
}
