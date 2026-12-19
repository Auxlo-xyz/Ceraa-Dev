package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTierForModel(t *testing.T) {
	t.Setenv("CERAA_MODEL_TIER", "")
	cases := []struct {
		model string
		ctx   int
		want  ModelTier
	}{
		{"qwen3-30b-a3b", 131072, TierSmall},
		{"llama-3.1-8b", 131072, TierSmall},
		{"qwen3-235b", 262144, TierLarge},
		{"gpt-5.6-luna", 272000, TierLarge},
		{"subq-savant-1.4", 131072, TierStandard},
		{"mystery", 32768, TierSmall},
	}
	for _, c := range cases {
		if got := TierForModel(c.model, c.ctx); got != c.want {
			t.Errorf("%s ctx %d: got %s want %s", c.model, c.ctx, got, c.want)
		}
	}
	t.Setenv("CERAA_MODEL_TIER", "small")
	if got := TierForModel("gpt-5.6-luna", 272000); got != TierSmall {
		t.Errorf("env override: got %s", got)
	}
}

func TestRenderBondCapsWholeLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bond.md")
	body := "# bond\n- Name is Emperor M.K\n- " + strings.Repeat("long preference ", 120) + "\n- Never use em dashes\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := RenderBond(path, BudgetsForTier(TierSmall).BondChars)
	if len(out) > BudgetsForTier(TierSmall).BondChars {
		t.Fatalf("over budget: %d", len(out))
	}
	if !strings.Contains(out, "Emperor M.K") || strings.Contains(out, "em dashes") {
		t.Fatalf("cap kept wrong lines:\n%s", out)
	}
	if RenderBond(filepath.Join(dir, "missing.md"), 1400) != "" {
		t.Fatal("missing bond must render empty")
	}
}

func TestConsolidateBondFromClaimsPreservesManual(t *testing.T) {
	dir := t.TempDir()
	claimsPath := filepath.Join(dir, "claims.jsonl")
	bondPath := filepath.Join(dir, "bond.md")
	if _, _, err := AddClaim(claimsPath, Claim{Type: ClaimProfile, Text: "Name is Emperor M.K", Source: "remember"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddClaim(claimsPath, Claim{Type: ClaimPreference, Text: "Prefers standard English", Source: "remember"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bondPath, []byte("Manual operator note.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Make the claim log newer than the bond so consolidation runs.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(claimsPath, future, future); err != nil {
		t.Fatal(err)
	}
	if err := ConsolidateBondIfStale(claimsPath, bondPath); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(bondPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{"Emperor M.K", "standard English", "Manual operator note.", "clm_"} {
		if !strings.Contains(got, want) {
			t.Errorf("bond missing %q:\n%s", want, got)
		}
	}
}

func TestEnsureMemoryLayout(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureMemoryLayout(dir); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"topics", "people", "groups"} {
		if _, err := os.Stat(filepath.Join(dir, sub)); err != nil {
			t.Errorf("missing %s: %v", sub, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "MEMORY.md")); !os.IsNotExist(err) {
		t.Errorf("MEMORY.md must not be scaffolded, stat err %v", err)
	}
}
