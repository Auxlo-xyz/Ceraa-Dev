package config

import (
	"strings"
	"testing"
	"time"
)

// Ranking order is measurable: identical text, identical age, only
// trust differs, so the owner-stated doc must win and the extractor
// guess must lose. Legacy trust (0) sits between them.
func TestMemoryRankingTrustOrder(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	text := "deploy release steps for the web tier checklist"
	docs := []MemoryDoc{
		{SessionID: "guess", Seq: 1, At: now.Add(-24 * time.Hour), Trust: 0.45, Source: "extractor", Memory: text},
		{SessionID: "legacy", Seq: 1, At: now.Add(-24 * time.Hour), Memory: text},
		{SessionID: "owner", Seq: 1, At: now.Add(-24 * time.Hour), Trust: 1, Source: "remember", Memory: text},
	}
	got := BuildMemoryIndex(docs).Match(MemoryQuery{Primary: "deploy release steps", Now: now})
	if len(got) != 3 {
		t.Fatalf("matches = %+v", got)
	}
	want := []string{"owner", "legacy", "guess"}
	for i, id := range want {
		if got[i].Doc.SessionID != id {
			t.Fatalf("rank %d = %s, want %s (all: %+v)", i, got[i].Doc.SessionID, id, got)
		}
	}
	if !(got[0].Score > got[1].Score && got[1].Score > got[2].Score) {
		t.Fatalf("scores not strictly ordered: %+v", got)
	}
}

// Decay: a stale low-trust doc drops out of matching entirely, a stale
// high-trust doc still surfaces, and naming the stale doc's declared
// entity verbatim rescues it.
func TestMemoryDecayStaleLowTrust(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	old := now.Add(-200 * 24 * time.Hour)
	docs := []MemoryDoc{
		{SessionID: "stale-guess", Seq: 1, At: old, Trust: 0.45, Source: "extractor",
			Entities: []string{"Acme Studio"}, Memory: "billing cadence for the studio retainer invoice"},
		{SessionID: "stale-owner", Seq: 1, At: old, Trust: 1, Source: "remember",
			Memory: "billing cadence for the studio retainer invoice"},
	}
	ix := BuildMemoryIndex(docs)
	got := ix.Match(MemoryQuery{Primary: "billing cadence retainer", Now: now})
	if len(got) != 1 || got[0].Doc.SessionID != "stale-owner" {
		t.Fatalf("stale low-trust must decay out, owner fact stays: %+v", got)
	}
	got = ix.Match(MemoryQuery{Primary: "billing cadence for Acme Studio", Now: now})
	found := false
	for _, m := range got {
		if m.Doc.SessionID == "stale-guess" {
			found = true
		}
	}
	if !found {
		t.Fatalf("exact entity must rescue the stale doc: %+v", got)
	}
}

// Scope exactness orders visible records without widening visibility:
// the asking group's own doc beats an identical shared doc, and an
// owner doc never surfaces in the group at all.
func TestMemoryRankingScopeExactnessAndIsolation(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	text := "weekly report sections and tone rules"
	docs := []MemoryDoc{
		{SessionID: "shared", Seq: 1, At: now, Privacy: PrivacyShared, Memory: text},
		{SessionID: "group", Seq: 1, At: now, Privacy: "telegram-group:-9", Memory: text},
		{SessionID: "owner", Seq: 1, At: now, Privacy: PrivacyOwner, Memory: text},
	}
	got := BuildMemoryIndex(docs).Match(MemoryQuery{
		Primary: "weekly report sections", PrivacyScope: "telegram-group:-9", Now: now,
	})
	if len(got) != 2 || got[0].Doc.SessionID != "group" || got[1].Doc.SessionID != "shared" {
		t.Fatalf("group scope order/isolation wrong: %+v", got)
	}
}

// Conflict discipline: two equal-trust versions of one keyed fact read
// back undetermined with both versions, never one settled answer.
func TestClaimConflictUndetermined(t *testing.T) {
	path := claimPath(t)
	for _, text := range []string{
		"The company legal name is Acme Studio Limited.",
		"The company legal name is Acme Studio LLC.",
	} {
		if _, _, err := AddClaim(path, Claim{
			Type: ClaimProfile, Text: text, Key: "company.legal_name",
			Source: "extractor", Confidence: "medium",
			Triggers: []string{"company", "legal", "name"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	active, err := ActiveClaims(path, "")
	if err != nil || len(active) != 2 {
		t.Fatalf("equal-trust versions must both stay active: %+v err=%v", active, err)
	}
	matches := MatchClaims(path, MemoryQuery{Primary: "what is the company legal name"})
	if len(matches) != 1 {
		t.Fatalf("conflict must surface as one undetermined match: %+v", matches)
	}
	m := matches[0]
	if !m.Undetermined || len(m.Claim.Conflicts) != 1 {
		t.Fatalf("match not marked undetermined with the other version: %+v", m)
	}
	joined := m.Claim.Text + strings.Join(m.Claim.Conflicts, " ")
	if !strings.Contains(joined, "Limited") || !strings.Contains(joined, "LLC") {
		t.Fatalf("both versions must ride along: %q", joined)
	}
	hits, err := SearchClaims(path, "legal name")
	if err != nil || len(hits) != 1 || !hits[0].Undetermined {
		t.Fatalf("search must also read undetermined: %+v err=%v", hits, err)
	}
}

// A strictly higher-trust version dominates: the loser is suppressed
// and the winner reads settled. An owner correction supersedes older
// versions in the same append, and a later extractor guess cannot
// retire or unsettle the owner's version.
func TestClaimConflictDominanceAndSupersedeRules(t *testing.T) {
	path := claimPath(t)
	guess, _, err := AddClaim(path, Claim{
		Type: ClaimProfile, Text: "The company legal name is Acme Studio LLC.",
		Key: "company.legal_name", Source: "extractor", Confidence: "medium",
		Triggers: []string{"company", "legal", "name"},
	})
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := AddClaim(path, Claim{
		Type: ClaimProfile, Text: "The company legal name is Acme Studio Limited.",
		Key: "company.legal_name", Source: "remember", Confidence: "high",
		Triggers: []string{"company", "legal", "name"},
	})
	if err != nil {
		t.Fatal(err)
	}
	old, ok, err := GetClaim(path, guess.ID)
	if err != nil || !ok || old.Status != ClaimSuperseded {
		t.Fatalf("owner correction must supersede the guess: %+v ok=%v err=%v", old, ok, err)
	}
	// A later low-trust contradiction neither retires nor unsettles it.
	if _, _, err := AddClaim(path, Claim{
		Type: ClaimProfile, Text: "The company legal name is Acme Holdings Inc.",
		Key: "company.legal_name", Source: "extractor", Confidence: "medium",
		Triggers: []string{"company", "legal", "name"},
	}); err != nil {
		t.Fatal(err)
	}
	matches := MatchClaims(path, MemoryQuery{Primary: "what is the company legal name"})
	if len(matches) != 1 || matches[0].Claim.ID != owner.ID || matches[0].Undetermined {
		t.Fatalf("dominant owner version must read settled alone: %+v", matches)
	}
}

// Conflicts never cross privacy scope: a group version of a key does
// not unsettle the owner's version, and vice versa.
func TestClaimConflictScopeIsolation(t *testing.T) {
	path := claimPath(t)
	if _, _, err := AddClaim(path, Claim{
		Type: ClaimProfile, Text: "The report tone is formal and plain.",
		Key: "report.tone", Source: "extractor", Confidence: "medium",
		Triggers: []string{"report", "tone"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddClaim(path, Claim{
		Type: ClaimProfile, Text: "The report tone is casual and warm.",
		Key: "report.tone", Source: "extractor", Confidence: "medium",
		Privacy: "telegram-group:-9", Triggers: []string{"report", "tone"},
	}); err != nil {
		t.Fatal(err)
	}
	matches := MatchClaims(path, MemoryQuery{Primary: "report tone", PrivacyScope: PrivacyOwner})
	if len(matches) != 1 || matches[0].Undetermined || !strings.Contains(matches[0].Claim.Text, "formal") {
		t.Fatalf("owner match polluted by group claim: %+v", matches)
	}
	matches = MatchClaims(path, MemoryQuery{Primary: "report tone", PrivacyScope: "telegram-group:-9"})
	if len(matches) != 1 || matches[0].Undetermined || !strings.Contains(matches[0].Claim.Text, "casual") {
		t.Fatalf("group match polluted by owner claim: %+v", matches)
	}
}
