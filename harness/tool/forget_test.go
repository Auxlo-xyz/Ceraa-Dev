package tool

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/operation"
	"ceraa/internal/config"
)

// The remember tool is retired: no registry entry, no schema. Forget
// remains as the standalone delete half, and legacy remember-source
// claims stay readable and retirable.
func TestRememberToolRetiredForgetRemains(t *testing.T) {
	reg := DefaultRegistry()
	if _, ok := reg.Get("remember"); ok {
		t.Fatal("remember tool still registered")
	}
	if _, ok := reg.Get("forget"); !ok {
		t.Fatal("forget tool missing from registry")
	}
}

func TestForgetLegacyRememberClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claims.jsonl")
	claim, _, err := config.AddClaim(path, config.Claim{
		Type: config.ClaimPreference, Source: "remember",
		Text: "User does not want em dashes used.", Triggers: []string{"em dash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if config.ClaimTrust(claim) != 1.0 {
		t.Fatalf("legacy remember trust = %v, want 1.0", config.ClaimTrust(claim))
	}
	// Recall search finds the legacy claim, recall open reads it whole.
	recall := &RecallMemoryTool{}
	searchOut, err := recall.Run(operation.Spec{Type: "recall", Args: map[string]any{
		"session": "all", "regex": "em dashes", "memory_dir": t.TempDir(), "claims_file": path,
	}})
	if err != nil || !strings.Contains(searchOut, "Saved facts that match:") {
		t.Fatalf("recall search: %q err=%v", searchOut, err)
	}
	openOut, err := recall.Run(operation.Spec{Type: "recall", Args: map[string]any{"claim": claim.ID, "claims_file": path}})
	if err != nil || !strings.Contains(openOut, "em dashes") {
		t.Fatalf("recall open claim: %q err=%v", openOut, err)
	}
	tool := &ForgetTool{}
	forget, err := tool.Translate(map[string]any{"id": claim.ID})
	if err != nil {
		t.Fatal(err)
	}
	if forget.Type != "forget" {
		t.Fatalf("spec type = %q, want forget", forget.Type)
	}
	forget.Args["claims_file"] = path
	out, err := tool.Run(forget)
	if err != nil || !strings.Contains(out, "forgotten") {
		t.Fatalf("forget: %q err=%v", out, err)
	}
}

func TestForgetValidation(t *testing.T) {
	tool := &ForgetTool{}
	if _, err := tool.Translate(map[string]any{}); err == nil {
		t.Fatal("bare forget accepted")
	}
}
