package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsolidateMemoryPagesIndexAndPrivacy(t *testing.T) {
	dir := t.TempDir()
	notes := filepath.Join(dir, "notes")
	claims := filepath.Join(dir, "claims.jsonl")
	bond := filepath.Join(dir, "bond.md")
	if err := os.MkdirAll(filepath.Join(notes, "topics"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notes, "topics", "ceraa.md"), []byte("---\nabout: Ceraa agent harness\n---\n\n# ceraa\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bond, []byte("Manual bond rule.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Claim{
		{Type: ClaimProfile, Text: "Name is Emperor M.K", Source: "remember"},
		{Type: ClaimPerson, Text: "Ada builds the frontend", Source: "remember", Entities: []string{"Ada Lovelace"}},
		{Type: ClaimPreference, Text: "Group prefers short answers", Source: "remember", Privacy: "telegram-group:-1001"},
	} {
		if _, _, err := AddClaim(claims, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := ConsolidateMemory(notes, claims, bond, ""); err != nil {
		t.Fatal(err)
	}

	bondRaw, _ := os.ReadFile(bond)
	if !strings.Contains(string(bondRaw), "Manual bond rule.") || !strings.Contains(string(bondRaw), "Emperor M.K") {
		t.Fatalf("bond wrong:\n%s", bondRaw)
	}
	if strings.Contains(string(bondRaw), "short answers") {
		t.Fatalf("group claim leaked into bond:\n%s", bondRaw)
	}
	people, _ := os.ReadFile(filepath.Join(notes, "people", "ada-lovelace.md"))
	if !strings.Contains(string(people), "Ada builds") {
		t.Fatalf("people page wrong:\n%s", people)
	}
	groups, _ := filepath.Glob(filepath.Join(notes, "groups", "*.md"))
	if len(groups) != 1 {
		t.Fatalf("group pages %v", groups)
	}
	groupRaw, _ := os.ReadFile(groups[0])
	if !strings.Contains(string(groupRaw), "short answers") || !strings.Contains(string(groupRaw), "telegram-group:-1001") {
		t.Fatalf("group page wrong:\n%s", groupRaw)
	}
	if strings.Contains(string(groupRaw), "Emperor M.K") {
		t.Fatalf("owner claim leaked into group page:\n%s", groupRaw)
	}
	index, _ := os.ReadFile(filepath.Join(notes, "MEMORY.md"))
	for _, want := range []string{"topics/ceraa", "people/ada-lovelace", "Ceraa agent harness"} {
		if !strings.Contains(string(index), want) {
			t.Fatalf("index missing %q:\n%s", want, index)
		}
	}
	// Idempotent: second pass byte-identical everywhere.
	before := map[string]string{}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			raw, _ := os.ReadFile(p)
			before[p] = string(raw)
		}
		return nil
	})
	if err := ConsolidateMemory(notes, claims, bond, ""); err != nil {
		t.Fatal(err)
	}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			raw, _ := os.ReadFile(p)
			if before[p] != string(raw) {
				t.Errorf("not idempotent: %s", p)
			}
		}
		return nil
	})
	// MEMORY.md excluded from matching corpus.
	for _, d := range LoadNoteDocsFrom(notes) {
		if d.Slug == "MEMORY" {
			t.Fatal("MEMORY.md in matching corpus")
		}
	}
}

func TestRenderBondManualSurvivesSmallCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bond.md")
	body := bondGeneratedOpen + "\n# bond\n" + strings.Repeat("- Generated preference line here.\n", 80) + bondGeneratedClose + "\nManual operator rule stays.\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := RenderBond(path, BudgetsForTier(TierSmall).BondChars)
	if len(out) > BudgetsForTier(TierSmall).BondChars {
		t.Fatalf("over budget %d", len(out))
	}
	if !strings.Contains(out, "Manual operator rule stays.") {
		t.Fatalf("manual crowded out:\n%s", out)
	}
}
