package tool

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/operation"
	"ceraa/internal/config"
)

func TestForgetRecallPrivacyScopes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claims.jsonl")
	group := "telegram-group:-1001"
	forget := &ForgetTool{}
	recall := &RecallMemoryTool{}

	// Seed claims the way harvest and legacy writes leave them: one
	// owner-shared, one owner-private, one group-scoped.
	if _, _, err := config.AddClaim(path, config.Claim{
		Type: config.ClaimPreference, Text: "Owner writing preference is private.",
		Privacy: config.PrivacyShared, Source: "compaction",
	}); err != nil {
		t.Fatal(err)
	}
	private, _, err := config.AddClaim(path, config.Claim{
		Type: config.ClaimPreference, Text: "Owner private writing preference.", Source: "remember",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.AddClaim(path, config.Claim{
		Type: config.ClaimDecision, Text: "Group writing decision stands.",
		Privacy: group, Source: "compaction",
	}); err != nil {
		t.Fatal(err)
	}
	claims, err := config.ActiveClaims(path, "")
	if err != nil || len(claims) != 3 {
		t.Fatalf("seeded claims: %+v err=%v", claims, err)
	}
	for _, c := range claims {
		if strings.Contains(c.Text, "Group writing") && c.Privacy != group {
			t.Fatalf("group claim privacy = %q, want %q", c.Privacy, group)
		}
	}

	// Group recall cannot open the owner-private claim.
	openSpec := operation.Spec{Type: "recall", Args: map[string]any{
		"claim": private.ID, "claims_file": path, "memory_scope": group,
	}}
	if _, err := recall.Run(openSpec); err == nil {
		t.Fatal("group opened owner-private claim")
	}
	openSpec.Args["memory_scope"] = config.PrivacyOwner
	if out, err := recall.Run(openSpec); err != nil || !strings.Contains(out, "Owner private") {
		t.Fatalf("owner private recall: %q err=%v", out, err)
	}

	// Group forget cannot retire the owner-private claim.
	forgetSpec, err := forget.Translate(map[string]any{"id": private.ID})
	if err != nil {
		t.Fatal(err)
	}
	forgetSpec.Args["claims_file"] = path
	forgetSpec.Args["memory_scope"] = group
	if _, err := forget.Run(forgetSpec); err == nil {
		t.Fatal("group forgot owner-private claim")
	}
	// Unresolved scope cannot write at all.
	noneSpec, err := forget.Translate(map[string]any{"id": private.ID})
	if err != nil {
		t.Fatal(err)
	}
	noneSpec.Args["claims_file"] = path
	noneSpec.Args["memory_scope"] = config.PrivacyNone
	if _, err := forget.Run(noneSpec); err == nil {
		t.Fatal("unresolved scope forgot a claim")
	}
}
