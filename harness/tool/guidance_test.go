package tool

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readPrompt(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	return string(raw)
}

// Guidance lives in the system prompt, so every offered tool has to be named
// there. If a tool is added and the prompt is not updated, the model gets a
// schema with no usage context, which is the state the prompt section exists
// to prevent. The subject is derived from the registry, not a hand list: a
// new builtin that nobody wrote guidance for fails here by construction.
//
// Offered, not All: a hidden tool is by definition not shown to the model, and
// writing it into the prompt would put the retired shape back in front of it,
// which is the whole reason it was hidden. Namespaced config MCP tools
// (name.tool) are the one exemption: they are operator-supplied, discovered
// through mcp_use search at runtime, and cannot be named in a shipped prompt.
// The builtin floor below keeps an empty or gutted registry from passing
// vacuously.
func TestPromptNamesEveryOfferedTool(t *testing.T) {
	prompt := readPrompt(t)
	offered := DefaultRegistryForUser("x").Offered()
	if len(offered) == 0 {
		t.Fatal("the registry offers no tools, so this test checked nothing")
	}
	builtins := 0
	for _, tool := range offered {
		name := tool.Name()
		if strings.Contains(name, ".") {
			continue // config MCP tool, see above
		}
		builtins++
		// Word-boundary match: "one" inside "someone" is not guidance.
		named := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)
		if !named.MatchString(prompt) {
			t.Errorf("offered tool %q is not named in the prompt, so the model has a schema with no usage guidance", name)
		}
		if strings.TrimSpace(tool.Description()) == "" {
			t.Errorf("offered tool %q has no description for the model to read", name)
		}
		if len(tool.Schema()) == 0 {
			t.Errorf("offered tool %q has an empty schema", name)
		}
	}
	if builtins < 15 {
		t.Fatalf("only %d builtin tools offered, want at least 15; the registry shrank or the exemption swallowed it", builtins)
	}
	// Surface-registered tools are not in the default registry, but the
	// prompt still has to name them or the model never reaches for them.
	// Each constructor is checked so a renamed tool fails here too.
	surface := []Tool{
		&ScheduleTool{},
		&SendMediaTool{},
		&TgReactTool{},
	}
	for _, tool := range surface {
		named := regexp.MustCompile(`\b` + regexp.QuoteMeta(tool.Name()) + `\b`)
		if !named.MatchString(prompt) {
			t.Errorf("surface tool %q is not named in the prompt", tool.Name())
		}
	}
	if !regexp.MustCompile(`\brun_batch\b`).MatchString(prompt) {
		t.Error("run_batch is not named in the prompt")
	}
}

// A description states what a tool is; the prompt states when to use it. Putting
// the guidance back in the description is what this split exists to prevent, so
// the common offenders are pinned here.
func TestDescriptionsCarryNoUsageGuidance(t *testing.T) {
	// Deliberately broad: an earlier version of this list held "Use this to" and
	// missed "Use this for", so a mutation that put guidance back passed. The
	// guard has to match the shape of the mistake, not one phrasing of it.
	phrases := []string{
		"use this", "use when", "use it to", "prefer this", "prefer it",
		"rather than", "ask free-form when", "instead of asking",
		"e.g. session persistence", "beyond knowledge cutoff",
	}
	checked := 0
	for _, tool := range DefaultRegistryForUser("x").All() {
		checked++
		description := tool.Description()
		lower := strings.ToLower(description)
		for _, phrase := range phrases {
			if strings.Contains(lower, phrase) {
				t.Errorf("%s description carries usage guidance (%q); that belongs in the prompt's toolrules section",
					tool.Name(), phrase)
			}
		}
	}
	if checked == 0 {
		t.Fatal("the registry is empty, so this test checked nothing")
	}
}

// The behavioural facts a schema cannot express must survive the trim. The
// subjects are looked up by name and a missing subject fails: a switch over
// whatever happens to be registered passes silently when the tool is renamed,
// which is exactly the drift this guards.
func TestDescriptionsKeepBehaviourFacts(t *testing.T) {
	reg := DefaultRegistryForUser("x")
	for name, fact := range map[string]string{
		"question": "buttons",
		"read":     "directory",
	} {
		tool, ok := reg.Get(name)
		if !ok {
			t.Errorf("tool %q is not registered, so its behaviour fact went unchecked", name)
			continue
		}
		if !strings.Contains(tool.Description(), fact) {
			t.Errorf("%s description lost the fact that %q applies: %q", name, fact, tool.Description())
		}
	}
}
