package coordinator

import (
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
	"ceraa/harness/tool"
)

// windowTestTool is a registry entry with just enough surface for the
// declaration code: a name, a description and an empty schema.
type windowTestTool struct {
	name string
	desc string
}

func (t windowTestTool) Name() string           { return t.name }
func (t windowTestTool) Description() string    { return t.desc }
func (t windowTestTool) Schema() map[string]any { return map[string]any{"type": "object"} }
func (t windowTestTool) Translate(map[string]any) (operation.Spec, error) {
	return operation.Spec{}, nil
}
func (t windowTestTool) TranslateResult(operation.Operation) string { return "" }
func (t windowTestTool) Run(operation.Spec) (string, error)         { return "ok", nil }

func toolDefNames(defs []llm.ToolDef) []string {
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return names
}

// The tools array is part of the cached prefix: once a window opens, a registry
// change must not reach the request, and must be announced instead.
func TestToolWindowFreezesDeclarations(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(windowTestTool{name: "alpha", desc: "first"})
	r := New(RunnerConfig{}, nil, reg)
	sess := &sessionstore.Session{}

	// The first run is the baseline: no deviation to announce.
	if notice := r.syncToolWindow(sess); notice != "" {
		t.Fatalf("baseline announced a change: %q", notice)
	}
	declared := func() map[string]bool {
		set := make(map[string]bool)
		for _, name := range toolDefNames(r.toolDefs(sess)) {
			if name != runBatchToolName {
				set[name] = true
			}
		}
		return set
	}
	if got := declared(); len(got) != 1 || !got["alpha"] {
		t.Fatalf("baseline declarations = %v", got)
	}

	reg.Register(windowTestTool{name: "beta", desc: "second"})

	if got := declared(); len(got) != 1 || !got["alpha"] {
		t.Fatalf("declarations changed mid-window: %v", got)
	}
	notice := r.syncToolWindow(sess)
	if !strings.Contains(notice, "beta") {
		t.Fatalf("notice does not state the deviation: %q", notice)
	}
	if again := r.syncToolWindow(sess); again != "" {
		t.Fatalf("the same deviation was announced twice: %q", again)
	}

	// A fold opens a new window, so the new set becomes the declaration.
	sess.PrefixRewrites++
	if notice := r.syncToolWindow(sess); notice != "" {
		t.Fatalf("a new window reported a deviation: %q", notice)
	}
	if got := declared(); len(got) != 2 || !got["beta"] {
		t.Fatalf("declarations after the fold = %v", got)
	}
}

// A tool that left the registry is still named by the frozen declaration, which
// is how the failure message can say "not available right now" rather than
// "unknown tool".
func TestDeclaredInWindowTellsRemovedFromUnknown(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(windowTestTool{name: "alpha", desc: "first"})
	r := New(RunnerConfig{}, nil, reg)
	sess := &sessionstore.Session{}
	r.syncToolWindow(sess)
	reg.Remove("alpha")

	if !r.declaredInWindow(sess, "alpha") {
		t.Error("a removed tool is no longer recognized as declared")
	}
	if r.declaredInWindow(sess, "never-existed") {
		t.Error("an unknown tool was reported as declared")
	}
}
