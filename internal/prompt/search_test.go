package prompt

import (
	"strings"
	"testing"

	sourceprompt "ceraa/prompt"
)

// ripgrep is the search tool, unconditionally. The prompt says so in its
// toolrules section, so ripgrep either exists or the deployment is broken
// and says so. The guidance used to ride a {{SEARCH}} placeholder resolved
// in code; the shipped text hardcodes the rg line, so the placeholder and
// its dead code path are gone and this pins the text itself.
func TestTheSearchLineNamesRipgrepAndNothingElse(t *testing.T) {
	resolved := Resolve(string(sourceprompt.System))
	if !strings.Contains(resolved, "rg -n") {
		t.Error("the shipped prompt does not give the rg invocation")
	}
	if !strings.Contains(resolved, "--glob") {
		t.Error("the shipped prompt does not mention --glob to filter")
	}
	if !strings.Contains(resolved, ".gitignore") {
		t.Error("the shipped prompt does not say ripgrep already respects .gitignore, so the model will exclude by hand")
	}
	if strings.Contains(resolved, "grep -rn") {
		t.Error("the shipped prompt still names grep as the search tool")
	}
}

// A prompt with no placeholder is passed through untouched.
func TestAPromptWithNoPlaceholderIsUntouched(t *testing.T) {
	text := "a prompt that says nothing about search"
	if got := resolvePlaceholders(text, "test"); got != text {
		t.Errorf("got %q, want it unchanged", got)
	}
}

// The shipped file must resolve, or the model receives a literal placeholder
// and goes looking for the string.
func TestTheShippedPromptResolvesToNoPlaceholder(t *testing.T) {
	resolved := Resolve(string(sourceprompt.System))
	if strings.Contains(resolved, "{{") {
		t.Error("the shipped prompt still contains a placeholder after substitution")
	}
	if !strings.Contains(resolved, "rg -n") {
		t.Error("the shipped prompt does not end up naming ripgrep")
	}
}
