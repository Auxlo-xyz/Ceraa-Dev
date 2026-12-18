package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const groupScope = "telegram-group:-1001"
const otherGroupScope = "telegram-group:-2002"

func TestClaimPrivacyScopes(t *testing.T) {
	path := claimPath(t)
	owner, _, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Owner prefers em dash free writing always.", Triggers: []string{"writing"}})
	if err != nil {
		t.Fatal(err)
	}
	if owner.Privacy != PrivacyOwner {
		t.Fatalf("legacy default privacy = %q, want owner", owner.Privacy)
	}
	group, _, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Group prefers em dash free writing always.", Privacy: groupScope, Triggers: []string{"writing"}})
	if err != nil {
		t.Fatal(err)
	}
	shared, _, err := AddClaim(path, Claim{Type: ClaimDecision, Text: "Shared writing rule for everyone here.", Privacy: PrivacyShared, Triggers: []string{"writing"}})
	if err != nil {
		t.Fatal(err)
	}

	// Same fact, different scope: separate records, no dedupe collision.
	sameText, isNew, err := AddClaim(path, Claim{Type: ClaimPreference, Text: owner.Text, Privacy: groupScope})
	if err != nil || !isNew || sameText.ID == owner.ID {
		t.Fatalf("group copy of owner fact: new=%v id=%s err=%v", isNew, sameText.ID, err)
	}

	q := MemoryQuery{Primary: "writing style for this draft please", PrivacyScope: groupScope}
	for _, m := range MatchClaims(path, q) {
		if m.Claim.ID == owner.ID {
			t.Fatal("owner claim matched into group scope")
		}
	}
	q.PrivacyScope = PrivacyOwner
	for _, m := range MatchClaims(path, q) {
		if m.Claim.ID == group.ID {
			t.Fatal("group claim matched into owner scope")
		}
	}

	hits, err := SearchClaimsScoped(path, "writing", groupScope)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.ID == owner.ID {
			t.Fatal("owner claim in group search")
		}
	}
	foundShared := false
	for _, h := range hits {
		if h.ID == shared.ID {
			foundShared = true
		}
	}
	if !foundShared {
		t.Fatal("shared claim missing from group search")
	}

	// Poisoning and deletion across scopes are refused.
	if _, _, err := AddClaim(path, Claim{Type: ClaimPreference, Text: "Replacement writing rule.", Privacy: groupScope, Supersedes: owner.ID}); err == nil {
		t.Fatal("group claim superseded owner claim")
	}
	if _, err := ForgetClaimScoped(path, owner.ID, groupScope); err == nil {
		t.Fatal("group run forgot owner claim")
	}
	if _, err := ForgetClaimScoped(path, shared.ID, groupScope); err == nil {
		t.Fatal("group run forgot shared claim")
	}
	if _, err := ForgetClaimScoped(path, group.ID, otherGroupScope); err == nil {
		t.Fatal("other group forgot group claim")
	}
	if _, err := ForgetClaimScoped(path, group.ID, groupScope); err != nil {
		t.Fatalf("group continuity forget: %v", err)
	}
	if _, err := ForgetClaimScoped(path, owner.ID, PrivacyOwner); err != nil {
		t.Fatalf("owner forget own claim: %v", err)
	}
}

func TestWritePrivacyNeverWidens(t *testing.T) {
	if got := WritePrivacy(groupScope, PrivacyShared); got != groupScope {
		t.Fatalf("group asked shared, got %q", got)
	}
	if got := WritePrivacy(groupScope, PrivacyOwner); got != groupScope {
		t.Fatalf("group asked owner, got %q", got)
	}
	if got := WritePrivacy(PrivacyOwner, PrivacyShared); got != PrivacyShared {
		t.Fatalf("owner asked shared, got %q", got)
	}
	if got := WritePrivacy(PrivacyNone, PrivacyShared); got != PrivacyNone {
		t.Fatalf("unresolved asked shared, got %q", got)
	}
	if PrivacyVisible(PrivacyNone, PrivacyOwner) || !PrivacyVisible(PrivacyNone, PrivacyShared) {
		t.Fatal("unresolved scope must see shared only")
	}
}

func TestNotePrivacyPartitionAndMatch(t *testing.T) {
	dir := t.TempDir()
	ownerUpdate := NoteUpdate{About: "ceraa ops", WorkDir: "ceraa", Decisions: []string{"Owner deploy uses the private relay token rotation."}}
	if err := UpsertNote(dir, "ceraa", ownerUpdate); err != nil {
		t.Fatal(err)
	}
	groupUpdate := NoteUpdate{About: "ceraa ops", WorkDir: "ceraa", Privacy: groupScope, Decisions: []string{"Group deploy uses the shared relay token rotation."}}
	if err := UpsertNote(dir, "ceraa", groupUpdate); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "ceraa.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "Group deploy") {
		t.Fatal("group note merged into owner note")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("note files = %v err=%v, want partitioned pair", entries, err)
	}

	q := MemoryQuery{Primary: "deploy relay token rotation procedure", WorkDir: "ceraa", PrivacyScope: groupScope}
	for _, m := range MatchNotes(dir, q) {
		if strings.Contains(m.Note.Body, "Owner deploy") {
			t.Fatal("owner note matched into group scope")
		}
	}
	q.PrivacyScope = PrivacyOwner
	for _, m := range MatchNotes(dir, q) {
		if strings.Contains(m.Note.Body, "Group deploy") {
			t.Fatal("group note matched into owner scope")
		}
	}
}
