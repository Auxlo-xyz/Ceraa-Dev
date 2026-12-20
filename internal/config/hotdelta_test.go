package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHotDeltaScopeCapAndShown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claims.jsonl")
	since := time.Now().UTC().Add(-time.Hour)
	add := func(c Claim) Claim {
		got, _, err := AddClaim(path, c)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ownerRule := add(Claim{Type: ClaimConstraint, Text: "Never push without asking.", Source: "remember", Privacy: PrivacyOwner})
	add(Claim{Type: ClaimProfile, Text: "Lives in Berlin.", Source: "remember", Privacy: PrivacyOwner})
	add(Claim{Type: ClaimConstraint, Text: "Group secret rule.", Source: "remember", Privacy: "telegram-group:-1001"})
	add(Claim{Type: ClaimPreference, Text: "Prefers blue.", Source: "extractor", Privacy: PrivacyOwner})
	// Legacy remember preferences no longer ride the overlay: only
	// constraints are hot, whatever wrote them.
	add(Claim{Type: ClaimPreference, Text: "Prefers green.", Source: "remember", Privacy: PrivacyOwner})

	block, ids := HotDeltaBlock(path, PrivacyOwner, since, nil, 1600, 8)
	if !strings.Contains(block, "Never push") || strings.Contains(block, "Group secret") ||
		strings.Contains(block, "Berlin") || strings.Contains(block, "Prefers blue") || strings.Contains(block, "Prefers green") {
		t.Fatalf("owner hot delta wrong:\n%s", block)
	}
	if len(ids) != 1 || ids[0] != ownerRule.ID {
		t.Fatalf("ids = %v", ids)
	}
	// Shown claims never re-inject.
	if block, _ := HotDeltaBlock(path, PrivacyOwner, since, map[string]bool{ownerRule.ID: true}, 1600, 8); block != "" {
		t.Fatalf("shown claim re-injected:\n%s", block)
	}
	// Group scope sees its own rule, never the owner's.
	block, _ = HotDeltaBlock(path, "telegram-group:-1001", since, nil, 1600, 8)
	if !strings.Contains(block, "Group secret") || strings.Contains(block, "Never push") {
		t.Fatalf("group hot delta wrong:\n%s", block)
	}
	// Claims at or before the snapshot watermark stay in the core only.
	if block, _ := HotDeltaBlock(path, PrivacyOwner, time.Now().UTC().Add(time.Hour), nil, 1600, 8); block != "" {
		t.Fatalf("pre-snapshot claim in overlay:\n%s", block)
	}
	// Cap: newest wins, block stays inside budget.
	for i := 0; i < 10; i++ {
		add(Claim{Type: ClaimConstraint, Text: "Rule number " + strings.Repeat("x", i+1) + " applies always.", Source: "remember", Privacy: PrivacyOwner})
	}
	block, ids = HotDeltaBlock(path, PrivacyOwner, since, nil, 400, 3)
	if len(block) > 400 || len(ids) > 3 {
		t.Fatalf("cap breached: %d chars %d ids\n%s", len(block), len(ids), block)
	}
}
