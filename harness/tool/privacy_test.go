package tool

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/operation"
	"ceraa/internal/config"
)

func TestRememberRecallPrivacyScopes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claims.jsonl")
	group := "telegram-group:-1001"
	remember := &RememberTool{}
	recall := &RecallMemoryTool{}

	ownerSpec, err := remember.Translate(map[string]any{
		"action": "remember", "type": "preference",
		"text": "Owner writing preference is private.", "privacy": "shared",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerSpec.Args["claims_file"] = path
	ownerSpec.Args["memory_scope"] = config.PrivacyOwner
	if _, err := remember.Run(ownerSpec); err != nil {
		t.Fatal(err)
	}
	// Owner explicitly shared, so the group may open it. A second,
	// unshared owner claim must stay invisible.
	claims, err := config.ActiveClaims(path, "")
	if err != nil || len(claims) != 1 || claims[0].Privacy != config.PrivacyShared {
		t.Fatalf("shared claim: %+v err=%v", claims, err)
	}
	private, _, err := config.AddClaim(path, config.Claim{Type: config.ClaimPreference, Text: "Owner private writing preference."})
	if err != nil {
		t.Fatal(err)
	}

	// A group run asking to share still writes group scope.
	groupSpec, err := remember.Translate(map[string]any{
		"action": "remember", "type": "decision",
		"text": "Group writing decision stands.", "privacy": "shared",
	})
	if err != nil {
		t.Fatal(err)
	}
	groupSpec.Args["claims_file"] = path
	groupSpec.Args["memory_scope"] = group
	if _, err := remember.Run(groupSpec); err != nil {
		t.Fatal(err)
	}
	claims, _ = config.ActiveClaims(path, "")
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
	forgetSpec, err := remember.Translate(map[string]any{"action": "forget", "id": private.ID})
	if err != nil {
		t.Fatal(err)
	}
	forgetSpec.Args["claims_file"] = path
	forgetSpec.Args["memory_scope"] = group
	if _, err := remember.Run(forgetSpec); err == nil {
		t.Fatal("group forgot owner-private claim")
	}
	// Unresolved scope cannot write at all.
	noneSpec, err := remember.Translate(map[string]any{
		"action": "remember", "type": "decision", "text": "Unresolved writing decision.",
	})
	if err != nil {
		t.Fatal(err)
	}
	noneSpec.Args["claims_file"] = path
	noneSpec.Args["memory_scope"] = config.PrivacyNone
	if _, err := remember.Run(noneSpec); err == nil {
		t.Fatal("unresolved scope wrote a claim")
	}
}
