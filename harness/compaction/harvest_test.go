package compaction

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/internal/config"
)

const harvestFixture = `## Goal
Ship the thing.
## Worth remembering long term
- rule: Never push without showing the diff first.
- correction [key: ui.accent]: The accent colour is purple, not blue.
- decision: Bond.md is the one standing memory file.
- preference: Prefers plain copyable download links.
- profile: This label is not taught and must be ignored.
- rule: Never push without showing the diff first.
- rule: yes
Prose around bullets is not a fact.
## Findings
- rule: Outside the harvest section, ignored entirely.
`

func TestParseMemoryHarvestLabelsKeysAndDedupe(t *testing.T) {
	got := parseMemoryHarvest(harvestFixture)
	if len(got) != 4 {
		t.Fatalf("parsed %d claims, want 4: %+v", len(got), got)
	}
	want := []struct {
		typ        config.ClaimType
		key        string
		correction bool
	}{
		{config.ClaimConstraint, "", false},
		{config.ClaimConstraint, "ui.accent", true},
		{config.ClaimDecision, "", false},
		{config.ClaimPreference, "", false},
	}
	for i, w := range want {
		if got[i].typ != w.typ || got[i].key != w.key || got[i].correction != w.correction {
			t.Errorf("claim %d = %+v, want type=%s key=%q correction=%v", i, got[i], w.typ, w.key, w.correction)
		}
	}
	if got := parseMemoryHarvest("## Worth remembering long term\n- none\n"); len(got) != 0 {
		t.Fatalf("none parsed as claims: %+v", got)
	}
}

func TestParseMemoryHarvestCapsAtEight(t *testing.T) {
	var b strings.Builder
	b.WriteString("## Worth remembering long term\n")
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&b, "- rule: Standing rule number %d applies always.\n", i)
	}
	if got := parseMemoryHarvest(b.String()); len(got) != maxHarvestClaims {
		t.Fatalf("parsed %d claims, want cap %d", len(got), maxHarvestClaims)
	}
}

func TestHarvestWritesClaimsOnceWithCompactionProvenance(t *testing.T) {
	claimsPath := filepath.Join(t.TempDir(), "claims.jsonl")
	written, err := HarvestMemoryClaims(claimsPath, "ses-1", config.PrivacyOwner, harvestFixture)
	if err != nil || written != 4 {
		t.Fatalf("written=%d err=%v", written, err)
	}
	claims, err := config.ActiveClaims(claimsPath, "")
	if err != nil || len(claims) != 4 {
		t.Fatalf("claims=%+v err=%v", claims, err)
	}
	for _, c := range claims {
		if c.Source != "compaction" || c.SessionID != "ses-1" || c.Privacy != config.PrivacyOwner || c.Confidence != "high" {
			t.Errorf("claim provenance wrong: %+v", c)
		}
	}
	// The same summary harvested again, as a merge or backfill would,
	// writes nothing new.
	written, err = HarvestMemoryClaims(claimsPath, "ses-1", config.PrivacyOwner, harvestFixture)
	if err != nil || written != 0 {
		t.Fatalf("re-harvest written=%d err=%v", written, err)
	}
}

func TestHarvestCorrectionSupersedesSameKey(t *testing.T) {
	claimsPath := filepath.Join(t.TempDir(), "claims.jsonl")
	old, _, err := config.AddClaim(claimsPath, config.Claim{
		Type: config.ClaimPreference, Text: "The accent colour is blue.",
		Key: "ui.accent", Source: "remember", Privacy: config.PrivacyOwner,
	})
	if err != nil {
		t.Fatal(err)
	}
	memory := "## Memory Harvest\n- correction [key: ui.accent]: The accent colour is purple, not blue.\n"
	if written, err := HarvestMemoryClaims(claimsPath, "ses-2", config.PrivacyOwner, memory); err != nil || written != 1 {
		t.Fatalf("written=%d err=%v", written, err)
	}
	active, err := config.ActiveClaims(claimsPath, "")
	if err != nil || len(active) != 1 || !strings.Contains(active[0].Text, "purple") {
		t.Fatalf("active after correction: %+v err=%v", active, err)
	}
	all, err := config.LoadClaims(claimsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range all {
		if c.ID == old.ID && c.Status != config.ClaimSuperseded {
			t.Fatalf("old claim not superseded: %+v", c)
		}
	}
}

func TestHarvestDoesNotResurrectForgottenClaim(t *testing.T) {
	claimsPath := filepath.Join(t.TempDir(), "claims.jsonl")
	memory := "## Memory Harvest\n- rule: Never push without showing the diff first.\n"
	if written, err := HarvestMemoryClaims(claimsPath, "ses-3", config.PrivacyOwner, memory); err != nil || written != 1 {
		t.Fatalf("written=%d err=%v", written, err)
	}
	active, _ := config.ActiveClaims(claimsPath, "")
	if _, err := config.ForgetClaim(claimsPath, active[0].ID); err != nil {
		t.Fatal(err)
	}
	written, err := HarvestMemoryClaims(claimsPath, "ses-3", config.PrivacyOwner, memory)
	if err != nil || written != 0 {
		t.Fatalf("resurrection written=%d err=%v", written, err)
	}
	if active, _ := config.ActiveClaims(claimsPath, ""); len(active) != 0 {
		t.Fatalf("forgotten claim resurrected: %+v", active)
	}
}

func TestHarvestStampsPrivacyAndFeedsHotDelta(t *testing.T) {
	claimsPath := filepath.Join(t.TempDir(), "claims.jsonl")
	since := time.Now().UTC().Add(-time.Minute)
	if _, err := HarvestMemoryClaims(claimsPath, "ses-owner", config.PrivacyOwner, harvestFixture); err != nil {
		t.Fatal(err)
	}
	if _, err := HarvestMemoryClaims(claimsPath, "ses-group", privacyGroup,
		"## Worth remembering long term\n- rule: Group standup notes stay inside this group.\n"); err != nil {
		t.Fatal(err)
	}

	ownerBlock, _ := config.HotDeltaBlock(claimsPath, config.PrivacyOwner, since, nil, 1600, 8)
	if !strings.Contains(ownerBlock, "Never push without showing the diff") {
		t.Fatalf("owner hot delta missing harvested rule:\n%s", ownerBlock)
	}
	if strings.Contains(ownerBlock, "Group standup") {
		t.Fatalf("group rule leaked into owner hot delta:\n%s", ownerBlock)
	}
	if strings.Contains(ownerBlock, "plain copyable") {
		t.Fatalf("ordinary preference rode the hot delta:\n%s", ownerBlock)
	}

	groupBlock, _ := config.HotDeltaBlock(claimsPath, privacyGroup, since, nil, 1600, 8)
	if !strings.Contains(groupBlock, "Group standup") || strings.Contains(groupBlock, "Never push") {
		t.Fatalf("group hot delta wrong scope:\n%s", groupBlock)
	}
}

func TestHarvestFeedsBondConsolidation(t *testing.T) {
	dir := t.TempDir()
	notesDir := filepath.Join(dir, "notes")
	claimsPath := filepath.Join(dir, "claims.jsonl")
	bondPath := filepath.Join(dir, "bond.md")
	if _, err := HarvestMemoryClaims(claimsPath, "ses-bond", config.PrivacyOwner, harvestFixture); err != nil {
		t.Fatal(err)
	}
	if err := config.ConsolidateMemory(notesDir, claimsPath, bondPath, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(bondPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Never push without showing the diff first", "Bond.md is the one standing memory file", "plain copyable download links"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("bond.md missing harvested fact %q:\n%s", want, raw)
		}
	}
	if rendered := config.RenderBond(bondPath, 4500); !strings.Contains(rendered, "Never push") {
		t.Errorf("rendered bond core missing harvested rule:\n%s", rendered)
	}
}

// The cue-word extractor is gone, not bypassed: no significance
// scoring, no correction fast-batch, no budget reserve, no idle
// extractor dependence anywhere in the production tree.
func TestNoCueWordExtractionPathRemains(t *testing.T) {
	for _, path := range []string{
		"extract.go",
		filepath.Join("..", "..", "internal", "memoryextract.go"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists; the extractor path must be removed", path)
		}
	}
	for _, path := range []string{
		filepath.Join("..", "..", "internal", "telegram", "idlecompact.go"),
		filepath.Join("..", "..", "internal", "notelearn.go"),
		filepath.Join("..", "..", "cmd", "memory.go"),
		"backfill.go",
		"harvest.go",
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, banned := range []string{
			"extractCorrectionWords", "deltaSignificance", "ExtractSessionDelta",
			"MemoryExtractor", "MEMORY_EXTRACT", "budget reserve", "fast-batch",
		} {
			if strings.Contains(string(raw), banned) {
				t.Errorf("%s still contains %q", path, banned)
			}
		}
	}
	if !strings.Contains(memoryTemplate, "## "+harvestHeading) {
		t.Error("compaction template does not teach the harvest section")
	}
	for _, label := range []string{"- rule:", "- correction", "- decision:", "- preference:"} {
		if !strings.Contains(memoryTemplate, label) {
			t.Errorf("compaction template does not teach %q bullets", label)
		}
	}
}

func TestHarvestAuthorAttributionByScope(t *testing.T) {
	memory := "## Worth remembering long term\n- rule: Pin the agenda before the standup starts.\n"
	// Owner-scope session stamps the owner.
	ownerPath := filepath.Join(t.TempDir(), "claims.jsonl")
	if _, err := HarvestMemoryClaims(ownerPath, "ses-o", config.PrivacyOwner, memory); err != nil {
		t.Fatal(err)
	}
	claims, _ := config.ActiveClaims(ownerPath, "")
	if len(claims) != 1 || claims[0].AuthorID != "owner" {
		t.Fatalf("owner harvest author: %+v", claims)
	}
	// Group fold with no named speaker stays unattributed: never
	// promoted to owner, and privacy stays the group's.
	groupPath := filepath.Join(t.TempDir(), "claims.jsonl")
	if _, err := HarvestMemoryClaims(groupPath, "ses-g", "telegram-group:42", memory); err != nil {
		t.Fatal(err)
	}
	claims, _ = config.ActiveClaims(groupPath, "")
	if len(claims) != 1 || claims[0].AuthorID != "" || claims[0].Privacy != "telegram-group:42" {
		t.Fatalf("group harvest author/privacy: %+v", claims)
	}
	// A caller that knows the speaker stamps them; scope unchanged.
	namedPath := filepath.Join(t.TempDir(), "claims.jsonl")
	if _, err := HarvestMemoryClaimsAs(namedPath, "ses-g2", "telegram-group:42", memory, "tg:777"); err != nil {
		t.Fatal(err)
	}
	claims, _ = config.ActiveClaims(namedPath, "")
	if len(claims) != 1 || claims[0].AuthorID != "tg:777" || claims[0].Privacy != "telegram-group:42" {
		t.Fatalf("named group harvest author/privacy: %+v", claims)
	}
}

// Stored summaries keep the legacy heading for good; the parser reads it
// exactly like the current one, key syntax included.
func TestParseMemoryHarvestReadsTheLegacyHeading(t *testing.T) {
	got := parseMemoryHarvest("## Objective\nShip it.\n## Memory Harvest\n- correction [key: ui.accent]: The accent colour is purple, not blue.\n")
	if len(got) != 1 || got[0].key != "ui.accent" || !got[0].correction {
		t.Fatalf("legacy heading parsed as %+v, want the keyed correction", got)
	}
}
