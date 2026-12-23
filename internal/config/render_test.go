package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The rendered bond is background, not filing: markers, the "# bond"
// heading, claim citations, dossier headings, capitalised unsettled
// labels, and topic paths stay in the file or go entirely, while
// manual text outside the markers is the operator's own words.
func TestRenderBondStripsMachinery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bond.md")
	body := bondGeneratedOpen + "\n# bond\n\n## User\n\nName is Emperor M.K. [clm_abc123]\n\n## Preferences\n\nPrefers standard English. [clm_def456]\n\n## Rules\n\nUNDETERMINED, conflicting versions, do not treat as settled: Never push without asking. | also: clm_999: Pushing is fine. [clm_aaa111]\n\n## Active topics\n\n- Ceraa agent harness (topics/ceraa.md)\n" + bondGeneratedClose + "\n\nManual operator note [clm_keepme] stays.\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := RenderBond(path, BudgetsForTier(TierLarge).BondChars)
	for _, want := range []string{
		"<bond>\n" + BondHeader,
		"## About them", "Name is Emperor M.K.",
		"## What they prefer", "Prefers standard English.",
		"## Things to always respect",
		"This is not settled yet, so do not treat either version as settled. One version says: Never push without asking. Another version says: Pushing is fine.",
		"## What has been coming up", "- Ceraa agent harness",
		"Manual operator note [clm_keepme] stays.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered bond missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{
		"ceraa:generated-bond", "# bond", "## User", "## Preferences", "## Rules",
		"## Active topics", "UNDETERMINED", "[clm_abc123]", "[clm_def456]",
		"topics/ceraa.md", "Standing core", "Already selected",
	} {
		if strings.Contains(out, banned) {
			t.Errorf("rendered bond leaked %q:\n%s", banned, out)
		}
	}
}

// Deterministic prose is written plainly in the first place: plain
// headings, unsettled versions as sentences, topics without paths.
// Citations stay in the file for checking.
func TestDeterministicBondProsePlainHeadings(t *testing.T) {
	claims := []Claim{
		{ID: "clm_1", Type: ClaimProfile, Text: "Name is Emperor M.K", Privacy: PrivacyOwner},
		{ID: "clm_2", Type: ClaimPreference, Text: "Prefers blue", Privacy: PrivacyOwner},
		{ID: "clm_3", Type: ClaimConstraint, Text: "Never push without asking.", Privacy: PrivacyOwner, Undetermined: true, Conflicts: []string{"clm_4: Pushing is fine."}},
	}
	docs := []NoteDoc{{Slug: "topics/ceraa", About: "Ceraa agent harness", Privacy: PrivacyOwner}}
	out := DeterministicBondProse(claims, docs)
	for _, want := range []string{
		"## About them", "## What they prefer", "## Things to always respect",
		"## What has been coming up", "- Ceraa agent harness",
		"This is not settled yet", "Another version says: Pushing is fine.",
		"[clm_1]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("deterministic prose missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{"## User", "## Rules", "UNDETERMINED", "topics/ceraa.md", "clm_4:"} {
		if strings.Contains(out, banned) {
			t.Errorf("deterministic prose leaked %q:\n%s", banned, out)
		}
	}
}

// Hot-delta: plain header, unsettled versions as sentences, and a
// single over-cap item shortened with an ellipsis instead of cut
// mid-word.
func TestHotDeltaPlainHeaderUnsettledAndEllipsis(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claims.jsonl")
	since := time.Now().UTC().Add(-time.Hour)
	if _, _, err := AddClaim(path, Claim{Type: ClaimConstraint, Text: "Never push without asking.", Source: "remember", Privacy: PrivacyOwner}); err != nil {
		t.Fatal(err)
	}
	block, _ := HotDeltaBlock(path, PrivacyOwner, since, nil, 1600, 8)
	if !strings.Contains(block, "<hot-delta>\n"+HotDeltaHeader+"\n- Never push without asking.") {
		t.Fatalf("hot delta header wrong:\n%s", block)
	}
	if strings.Contains(block, "standing core was frozen") || strings.Contains(block, "override older memory") {
		t.Fatalf("version-control language leaked:\n%s", block)
	}

	long := strings.Repeat("a very long rule about pushing ", 12)
	if _, _, err := AddClaim(path, Claim{Type: ClaimConstraint, Text: long, Source: "remember", Privacy: PrivacyOwner}); err != nil {
		t.Fatal(err)
	}
	block, ids := HotDeltaBlock(path, PrivacyOwner, since, nil, 320, 8)
	if len(block) > 320 {
		t.Fatalf("hot delta over cap: %d chars\n%s", len(block), block)
	}
	if len(ids) == 0 || !strings.Contains(block, "...") {
		t.Fatalf("over-cap item not shortened with ellipsis: ids=%v\n%s", ids, block)
	}
}

func TestEllipsisLineWordAndRuneBoundary(t *testing.T) {
	if got := EllipsisLine("- a rule about pushing things", 18); got != "- a rule about..." {
		t.Fatalf("ellipsis = %q", got)
	}
	if got := EllipsisLine("- café rule here", 10); strings.ContainsRune(got, '�') || len(got) > 10 {
		t.Fatalf("ellipsis split a rune: %q", got)
	}
	if got := EllipsisLine("- short", 40); got != "- short" {
		t.Fatalf("short line changed: %q", got)
	}
}
