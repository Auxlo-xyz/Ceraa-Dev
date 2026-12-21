package compaction

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

func saveTestSession(t *testing.T, dir, id string, msgs []sessionstore.Message) {
	t.Helper()
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: id, Messages: msgs}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	// The matcher caches stores per dir; point it at this test's store.
	sessionStoreCache.Lock()
	sessionStoreCache.byDir[dir] = store
	sessionStoreCache.Unlock()
}

func TestUncompactedSessionMatchesAndRecallSearchOpen(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	saveTestSession(t, dir, "ses-yesterday", []sessionstore.Message{
		{Role: llm.RoleUser, Content: "We decided the streamleap cutover uses the blue relay"},
		{Role: llm.RoleAssistant, Content: "Cutover plan recorded."},
	})
	matches := MatchMemories(dir, config.MemoryQuery{
		Primary:        "what did we decide about the streamleap cutover relay",
		CurrentSession: "ses-today",
	})
	found := false
	for _, m := range matches {
		if m.Doc.SessionID == "ses-yesterday" && m.Doc.Uncompacted {
			found = true
		}
	}
	if !found {
		t.Fatalf("uncompacted session did not match: %+v", matches)
	}
	// The asking session never matches its own uncompacted document.
	self := MatchMemories(dir, config.MemoryQuery{
		Primary:        "streamleap cutover blue relay decision",
		CurrentSession: "ses-yesterday",
	})
	for _, m := range self {
		if m.Doc.Uncompacted && m.Doc.SessionID == "ses-yesterday" {
			t.Fatalf("session matched itself: %+v", m)
		}
	}
	out, err := SearchMemory(dir, "ses-yesterday", "streamleap", RecallOptions{})
	if err != nil || !strings.Contains(out, "blue relay") {
		t.Fatalf("recall search = %q, %v", out, err)
	}
	out, err = OpenMemory(dir, "ses-yesterday", 0)
	if err != nil || !strings.Contains(out, "uncompacted") || !strings.Contains(out, "streamleap") {
		t.Fatalf("recall open = %q, %v", out, err)
	}
	out, err = SearchAllMemories(dir, "streamleap")
	if err != nil || !strings.Contains(out, "ses-yesterday") {
		t.Fatalf("recall search all = %q, %v", out, err)
	}
}

func TestCrossSessionClaimMatchAndNoMatch(t *testing.T) {
	dir := t.TempDir()
	claimsFile := dir + "/claims.jsonl"
	if _, _, err := config.AddClaim(claimsFile, config.Claim{
		Type: config.ClaimDecision, Text: "The streamleap cutover uses the blue relay.",
		SessionID: "ses-yesterday", Source: "extractor", Confidence: "high",
		Triggers: []string{"streamleap", "cutover", "relay"},
	}); err != nil {
		t.Fatal(err)
	}
	matched := config.MatchClaims(claimsFile, config.MemoryQuery{Primary: "streamleap cutover relay plan", CurrentSession: "ses-today"})
	if len(matched) != 1 {
		t.Fatalf("yesterday decision did not match fresh session: %+v", matched)
	}
	unmatched := config.MatchClaims(claimsFile, config.MemoryQuery{Primary: "what is for lunch today", CurrentSession: "ses-today"})
	if len(unmatched) != 0 {
		t.Fatalf("unrelated message matched a claim: %+v", unmatched)
	}
}

// The asking session writes on every message, so its live stamp must not
// invalidate the index it can never match against; a different session's
// query still rebuilds and sees the fresh document.
func TestMatchMemoriesAskingSessionDoesNotInvalidateIndex(t *testing.T) {
	useFazeDocs(t)
	dir := t.TempDir()
	saveTestSession(t, dir, "ses-asker-cache", []sessionstore.Message{
		{Role: llm.RoleUser, Content: "The harborlight ferry timetable changes in winter"},
	})
	saveTestSession(t, dir, "ses-other-cache", []sessionstore.Message{
		{Role: llm.RoleUser, Content: "The quarry beacon inspection is due in spring"},
	})
	MatchMemories(dir, config.MemoryQuery{Primary: "harborlight ferry", CurrentSession: "ses-asker-cache"})
	// The asking session moves on; force its cached stamp stale so the
	// test does not depend on timestamp granularity.
	saveTestSession(t, dir, "ses-asker-cache", []sessionstore.Message{
		{Role: llm.RoleUser, Content: "The harborlight ferry now docks at the zephyr pier"},
	})
	memoryCacheMu.Lock()
	entry := memoryCache[dir]
	stale := entry.stamps["live:ses-asker-cache"].Add(-1)
	entry.stamps["live:ses-asker-cache"] = stale
	memoryCache[dir] = entry
	memoryCacheMu.Unlock()

	MatchMemories(dir, config.MemoryQuery{Primary: "quarry beacon", CurrentSession: "ses-asker-cache"})
	memoryCacheMu.Lock()
	afterAsker := memoryCache[dir].stamps["live:ses-asker-cache"]
	memoryCacheMu.Unlock()
	if !afterAsker.Equal(stale) {
		t.Fatalf("asking session write rebuilt the index: stamp %v, want cached %v", afterAsker, stale)
	}

	matches := MatchMemories(dir, config.MemoryQuery{Primary: "zephyr pier harborlight", CurrentSession: "ses-other-cache"})
	found := false
	for _, m := range matches {
		if m.Doc.SessionID == "ses-asker-cache" && m.Doc.Uncompacted {
			found = true
		}
	}
	if !found {
		t.Fatalf("other session did not see the fresh asking-session document: %+v", matches)
	}
	memoryCacheMu.Lock()
	afterOther := memoryCache[dir].stamps["live:ses-asker-cache"]
	memoryCacheMu.Unlock()
	if afterOther.Equal(stale) {
		t.Fatal("other session query did not rebuild the index")
	}
}
