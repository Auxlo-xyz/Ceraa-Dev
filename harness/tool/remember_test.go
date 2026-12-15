package tool

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/operation"
)

func TestRememberForgetRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claims.jsonl")
	tool := &RememberTool{}
	spec, err := tool.Translate(map[string]any{
		"action": "remember", "type": "preference",
		"text": "User does not want em dashes used.", "triggers": []any{"em dash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["claims_file"] = path
	spec.Args["session_id"] = "test-session"
	out, err := tool.Run(spec)
	if err != nil || !strings.Contains(out, "remembered clm_") {
		t.Fatalf("remember: %q err=%v", out, err)
	}
	// Recall search finds the claim, recall open reads it whole.
	recall := &RecallMemoryTool{}
	searchOut, err := recall.Run(operation.Spec{Type: "recall", Args: map[string]any{
		"session": "all", "regex": "em dashes", "memory_dir": t.TempDir(), "claims_file": path,
	}})
	if err != nil || !strings.Contains(searchOut, "claims:") {
		t.Fatalf("recall search: %q err=%v", searchOut, err)
	}
	id := strings.Fields(strings.Split(out, "remembered ")[1])[0]
	openOut, err := recall.Run(operation.Spec{Type: "recall", Args: map[string]any{"claim": id, "claims_file": path}})
	if err != nil || !strings.Contains(openOut, "em dashes") {
		t.Fatalf("recall open claim: %q err=%v", openOut, err)
	}
	forget, err := tool.Translate(map[string]any{"action": "forget", "id": id})
	if err != nil {
		t.Fatal(err)
	}
	forget.Args["claims_file"] = path
	out, err = tool.Run(forget)
	if err != nil || !strings.Contains(out, "forgotten") {
		t.Fatalf("forget: %q err=%v", out, err)
	}
}

func TestRememberValidation(t *testing.T) {
	tool := &RememberTool{}
	if _, err := tool.Translate(map[string]any{"action": "remember", "type": "vibe", "text": "x"}); err == nil {
		t.Fatal("invented type accepted")
	}
	if _, err := tool.Translate(map[string]any{"action": "forget"}); err == nil {
		t.Fatal("bare forget accepted")
	}
}
