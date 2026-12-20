package config

import (
	"path/filepath"
	"testing"
)

func claimPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "claims.jsonl")
}

func TestClaimAddDedupSupersedeForget(t *testing.T) {
	path := claimPath(t)
	c, isNew, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Alex prefers standard English in formal writing.", Source: "remember"})
	if err != nil || !isNew {
		t.Fatalf("add: new=%v err=%v", isNew, err)
	}
	dup, isNew, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "alex prefers standard english in formal writing."})
	if err != nil || isNew || dup.ID != c.ID {
		t.Fatalf("dedup: new=%v id=%s err=%v", isNew, dup.ID, err)
	}
	next, isNew, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Alex prefers standard English in all conversation.", Supersedes: c.ID})
	if err != nil || !isNew {
		t.Fatalf("supersede add: new=%v err=%v", isNew, err)
	}
	active, err := ActiveClaims(path, "")
	if err != nil || len(active) != 1 || active[0].ID != next.ID {
		t.Fatalf("active after supersede: %+v err=%v", active, err)
	}
	old, ok, err := GetClaim(path, c.ID)
	if err != nil || !ok || old.Status != ClaimSuperseded {
		t.Fatalf("old claim: %+v ok=%v err=%v", old, ok, err)
	}
	if _, err := ForgetClaim(path, next.ID); err != nil {
		t.Fatalf("forget: %v", err)
	}
	active, _ = ActiveClaims(path, "")
	if len(active) != 0 {
		t.Fatalf("active after forget: %+v", active)
	}
}

func TestClaimValidation(t *testing.T) {
	path := claimPath(t)
	if _, _, err := AddClaim(path, Claim{Type: "vibe", Text: "x"}); err == nil {
		t.Fatal("invented type accepted")
	}
	if _, _, err := AddClaim(path, Claim{Type: ClaimProfile, Text: "maybe lives somewhere", Confidence: "low"}); err == nil {
		t.Fatal("low confidence accepted")
	}
	if _, _, err := AddClaim(path, Claim{Type: ClaimProfile, Text: "  "}); err == nil {
		t.Fatal("empty text accepted")
	}
}

func TestMatchClaimsSurfacesRelevantOnly(t *testing.T) {
	path := claimPath(t)
	seed := []Claim{
		{Type: ClaimPreference, Text: "Emperor M.K does not want em dashes used in any writing.", Triggers: []string{"em dash", "punctuation"}},
		{Type: ClaimPreference, Text: "Emperor M.K likes a blue theme for interfaces.", Triggers: []string{"blue", "theme", "color"}},
		{Type: ClaimProfile, Text: "Teammates are based in Nigeria, Germany, Canada, Japan and Australia, each in their local timezone.", Triggers: []string{"Nigeria", "Germany", "Canada", "Japan", "Australia", "timezone"}},
		{Type: ClaimConstraint, Text: "For Mercor and Begun only surface roles verified to have no AI interview.", Triggers: []string{"Mercor", "Begun", "interview"}},
		{Type: ClaimDecision, Text: "Ceraa memory is a matching system, less context more work, no standing memory file.", Triggers: []string{"memory", "matching", "context"}},
		{Type: ClaimPerson, Text: "Trey called for removing WhatsApp from Ceraa over ban risk.", Scope: "person:Trey", Entities: []string{"Trey"}},
	}
	for _, c := range seed {
		if _, _, err := AddClaim(path, c); err != nil {
			t.Fatal(err)
		}
	}
	matches := MatchClaims(path, MemoryQuery{Primary: "write this without em dashes please, punctuation matters"})
	if len(matches) == 0 {
		t.Fatal("relevant claim not surfaced")
	}
	found := false
	for _, m := range matches {
		if m.Claim.Type == ClaimPreference && m.Snippet != "" {
			found = true
		}
		if m.Claim.Scope == "person:Trey" {
			t.Fatal("irrelevant person claim surfaced")
		}
	}
	if !found {
		t.Fatalf("em dash claim missing: %+v", matches)
	}
	none := MatchClaims(path, MemoryQuery{Primary: "quantum chromodynamics lattice gauge simulation"})
	if len(none) != 0 {
		t.Fatalf("irrelevant query surfaced claims: %+v", none)
	}
}

func TestMatchClaimsSupersededAbsentAndProjectScope(t *testing.T) {
	path := claimPath(t)
	old, _, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Releases ship on Fridays for the ceraa project.", Scope: "project:ceraa"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Releases never ship on Fridays for the ceraa project.", Scope: "project:ceraa", Supersedes: old.ID}); err != nil {
		t.Fatal(err)
	}
	// Wrong workspace: project claim stays home.
	if m := MatchClaims(path, MemoryQuery{Primary: "when do releases ship on Fridays", WorkDir: "otherproj"}); len(m) != 0 {
		t.Fatalf("project claim leaked: %+v", m)
	}
	m := MatchClaims(path, MemoryQuery{Primary: "when do releases ship on Fridays", WorkDir: "ceraa"})
	for _, match := range m {
		if match.Claim.ID == old.ID {
			t.Fatal("superseded claim surfaced")
		}
	}
}

func TestSearchClaims(t *testing.T) {
	path := claimPath(t)
	if _, _, err := AddClaim(path, Claim{Type: ClaimProfile, Text: "GitHub handle is EmperorMK.", Triggers: []string{"github"}}); err != nil {
		t.Fatal(err)
	}
	hits, err := SearchClaims(path, "github")
	if err != nil || len(hits) != 1 {
		t.Fatalf("search: %+v err=%v", hits, err)
	}
}
