package tool

import (
	"strings"
	"testing"
)

// The prompt is the model-facing spec (docs/invariants.txt section 8),
// and it drifted from code in four checkable places at once: one
// confirm, mcp confinement, summary exemptions, and Anomis
// provisioning. These pins assert the corrected claims as intent, not
// exact phrasing beyond the load-bearing tokens, so a compression pass
// can reword but cannot silently restore the stale claims.
func TestPromptClaimsMatchCode(t *testing.T) {
	prompt := readPrompt(t)

	// Retired or alias-only names must not be presented as live tools.
	// edit_line and batch_edit_file are argument-shape aliases of edit,
	// get_goal and todowrite are gone, inspect was never registered.
	for _, stale := range []string{"edit_line", "batch_edit_file", "get_goal", "todowrite"} {
		if strings.Contains(prompt, stale) {
			t.Errorf("prompt names retired tool %q; the registry has no such tool", stale)
		}
	}

	claims := []struct {
		name string
		want []string
	}{
		// one.go Translate requires confirm=true only for PUT, PATCH,
		// DELETE; GET and POST are exempt, and NeedsPermission still
		// asks on every run.
		{"one confirm exemption", []string{"confirm=true only for PUT/PATCH/DELETE", "GET/POST exempt"}},
		// mcpuse.go/mcpinst.go: scrubbed env, HOME/TMPDIR in the
		// mcp's own dir, resource caps, workspace cwd for the config
		// lane. No filesystem confinement exists to claim.
		{"mcp confinement truth", []string{"not filesystem-confined", "scrubbed env"}},
		// coordinator summaryExemptTools; enforcement is Telegram-only
		// (ToolSummaries is set in the telegram bridge).
		{"summary exemptions", []string{"except tg_react, question, and goal", "Telegram enforces"}},
		// anomis.go: opt-in mcps.yaml entry, nothing auto-registers.
		{"anomis opt-in truth", []string{"Anomis is not auto-registered", "opt-in mcps.yaml"}},
	}
	for _, claim := range claims {
		for _, want := range claim.want {
			if !strings.Contains(prompt, want) {
				t.Errorf("prompt lost the %s claim %q; check it against code before rewording", claim.name, want)
			}
		}
	}

	// The stale claims themselves, in case a rewrite reintroduces
	// them beside the corrected ones.
	for _, stale := range []string{
		"Anomis is provisioned",
		"writes confined to $CERAA_HOME/mcps",
		"writes need confirm",
	} {
		if strings.Contains(prompt, stale) {
			t.Errorf("prompt still carries stale claim %q", stale)
		}
	}
}
