package tool

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

func TestRecallTailScopeCheckedAndBounded(t *testing.T) {
	dir := t.TempDir()
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []sessionstore.Message{
		{Role: llm.RoleUser, Content: "<recent-sessions>\nsecret headline\n</recent-sessions>\n\nfirst task"},
		{Role: llm.RoleTool, Content: "tool noise", ToolResult: "tool noise"},
		{Role: llm.RoleAssistant, Content: "first answer"},
	}
	for i := 0; i < 8; i++ {
		msgs = append(msgs,
			sessionstore.Message{Role: llm.RoleUser, Content: "task " + string(rune('a'+i))},
			sessionstore.Message{Role: llm.RoleAssistant, Content: "answer " + string(rune('a'+i))},
		)
	}
	if err := store.Save(&sessionstore.Session{ID: "live", Title: "Live", Scope: "owner", Version: 2, Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&sessionstore.Session{ID: "grp", Title: "Group", Scope: "telegram-group:-100", Version: 2, Messages: msgs}); err != nil {
		t.Fatal(err)
	}

	tool := &RecallMemoryTool{}
	spec, err := tool.Translate(map[string]any{"action": "tail", "session": "live"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["sessionstore_dir"] = dir
	spec.Args["recent_scope"] = "owner"
	out, err := tool.Run(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "session:live") || !strings.Contains(out, "answer h") {
		t.Fatalf("tail missing newest messages: %q", out)
	}
	if strings.Contains(out, "tool noise") || strings.Contains(out, "secret headline") {
		t.Fatalf("tail leaked tool output or injected block: %q", out)
	}
	if got := strings.Count(out, "\n"); got > 6 {
		t.Fatalf("tail unbounded: %d lines in %q", got, out)
	}

	// Wrong scope and unstamped scope both refuse.
	for _, scope := range []string{"telegram-group:-100", ""} {
		spec.Args["recent_scope"] = scope
		if _, err := tool.Run(spec); err == nil {
			t.Fatalf("tail allowed scope %q", scope)
		}
	}
	// A group session is not readable from owner scope.
	spec, err = tool.Translate(map[string]any{"action": "tail", "session": "grp"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["sessionstore_dir"] = dir
	spec.Args["recent_scope"] = "owner"
	if _, err := tool.Run(spec); err == nil {
		t.Fatal("tail read a group session from owner scope")
	}
	// Tail requires a named session.
	if _, err := tool.Translate(map[string]any{"action": "tail"}); err == nil {
		t.Fatal("tail without session accepted")
	}
}
