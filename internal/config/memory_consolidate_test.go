package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	legacy := "---\nabout: Memory index\ntags: [generated]\n---\n\n" +
		memoryGeneratedOpen + "\n# Memory\n\n- [stale](stale.md): stale generated line\n" + memoryGeneratedClose +
		"\n\nManual memory note: Emperor M.K keeps release notes short.\n"
	if err := os.WriteFile(filepath.Join(notes, "MEMORY.md"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// A bond.md inside the notes tree is the standing memory file, never
	// a matchable note.
	if err := os.WriteFile(filepath.Join(notes, "bond.md"), []byte("# bond\n- index secret\n"), 0o600); err != nil {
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
	if _, err := os.Stat(filepath.Join(notes, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("legacy MEMORY.md not removed, stat err %v", err)
	}
	for _, want := range []string{
		"## Detail index", "notes/topics/ceraa.md", "notes/people/ada-lovelace.md",
		"Ceraa agent harness", "Manual memory note: Emperor M.K keeps release notes short.",
	} {
		if !strings.Contains(string(bondRaw), want) {
			t.Fatalf("bond missing %q:\n%s", want, bondRaw)
		}
	}
	if strings.Contains(string(bondRaw), "stale generated line") {
		t.Fatalf("stale generated index carried over:\n%s", bondRaw)
	}
	// Rendered core slice: facts and bond manual only. Detail index,
	// migrated manual, and group page names stay below the slice.
	rendered := RenderBond(bond, BudgetsForTier(TierLarge).BondChars)
	for _, want := range []string{"Emperor M.K", "Manual bond rule."} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered bond missing %q:\n%s", want, rendered)
		}
	}
	for _, banned := range []string{"Detail index", "Manual memory note", "notes/topics/ceraa.md", "groups/group-"} {
		if strings.Contains(rendered, banned) {
			t.Fatalf("rendered bond leaked %q:\n%s", banned, rendered)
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
	// bond.md and legacy MEMORY.md excluded from matching corpus.
	for _, d := range LoadNoteDocsFrom(notes) {
		if d.Slug == "MEMORY" || d.Slug == "bond" {
			t.Fatalf("%s in matching corpus", d.Slug)
		}
	}
	// Core-only rewrite preserves the folded index and migrated manual,
	// and does not resurrect MEMORY.md.
	t.Setenv("CERAA_NOTES_DIR", notes)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(claims, future, future); err != nil {
		t.Fatal(err)
	}
	if err := ConsolidateBondIfStale(claims, bond); err != nil {
		t.Fatal(err)
	}
	bondRaw, _ = os.ReadFile(bond)
	for _, want := range []string{"## Detail index", "Manual memory note", "Manual bond rule."} {
		if !strings.Contains(string(bondRaw), want) {
			t.Fatalf("core rewrite dropped %q:\n%s", want, bondRaw)
		}
	}
	if _, err := os.Stat(filepath.Join(notes, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("MEMORY.md resurrected, stat err %v", err)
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

func TestConsolidateMemoryScaffoldOnlyLegacyMemory(t *testing.T) {
	dir := t.TempDir()
	notes := filepath.Join(dir, "notes")
	claims := filepath.Join(dir, "claims.jsonl")
	bond := filepath.Join(dir, "bond.md")
	if err := os.MkdirAll(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	scaffold := "# Memory\n\nStanding core lives in bond.md. Detail lives in topics/, people/, and groups/ notes, matched per message and readable on demand.\n"
	if err := os.WriteFile(filepath.Join(notes, "MEMORY.md"), []byte(scaffold), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ConsolidateMemory(notes, claims, bond, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(notes, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("legacy MEMORY.md not removed, stat err %v", err)
	}
	raw, _ := os.ReadFile(bond)
	if strings.Contains(string(raw), "Memory notes") || strings.Contains(string(raw), "Standing core lives") {
		t.Fatalf("scaffold boilerplate migrated:\n%s", raw)
	}
	if !strings.Contains(string(raw), "## Detail index") {
		t.Fatalf("detail index missing from bond:\n%s", raw)
	}
}

func TestRenderBondIgnoresDetailIndexChurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bond.md")
	core := bondGeneratedOpen + "\n# bond\n\n## User\n\nName is Emperor M.K. [clm_1]\n" + bondGeneratedClose + "\n\nManual rule.\n"
	first := core + "\n" + memoryGeneratedOpen + "\n## Detail index\n\n- [topics/a](notes/topics/a.md)\n" + memoryGeneratedClose + "\n"
	second := core + "\n" + memoryGeneratedOpen + "\n## Detail index\n\n- [topics/b](notes/topics/b.md)\n- [groups/group-x](notes/groups/group-x.md)\n" + memoryGeneratedClose +
		"\n\n" + migratedMemoryOpen + "\n## Memory notes\n\nMigrated manual.\n" + migratedMemoryClose + "\n"
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	before := RenderBond(path, BudgetsForTier(TierSmall).BondChars)
	if err := os.WriteFile(path, []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	after := RenderBond(path, BudgetsForTier(TierSmall).BondChars)
	if before != after {
		t.Fatalf("index churn moved rendered core:\n%s\n---\n%s", before, after)
	}
}
