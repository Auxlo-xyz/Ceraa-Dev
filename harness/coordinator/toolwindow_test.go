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

// A Dev Mode flip, and only a flip, unfreezes an existing window: the next
// run rebuilds declarations once under the new generation, then freezes
// again. No flip keeps the frozen snapshot even if the registry drifted.
func TestToolWindowUnfreezesOnlyOnDevModeFlip(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(windowTestTool{name: "alpha", desc: "first"})
	sess := &sessionstore.Session{}

	// Baseline frozen under generation 0 without summaries, like a session
	// that predates Dev Mode.
	r := New(RunnerConfig{}, nil, reg)
	r.syncToolWindow(sess)
	hasSummary := func() bool {
		for _, d := range r.toolDefs(sess) {
			if d.Name != "alpha" {
				continue
			}
			props, _ := d.Parameters["properties"].(map[string]any)
			_, ok := props["summary"]
			return ok
		}
		return false
	}
	if hasSummary() {
		t.Fatal("baseline window unexpectedly carries summary")
	}

	// Registry drift without a flip: still frozen, summary still absent.
	reg.Register(windowTestTool{name: "beta", desc: "second"})
	r.cfg.ToolSummaries = true
	if notice := r.syncToolWindow(sess); notice == "" {
		t.Fatal("drift without a flip should still announce deviation")
	}
	if hasSummary() {
		t.Fatal("window unfroze without a Dev Mode flip")
	}

	// Flip: generation bumps, next sync rebuilds silently with summary.
	r.cfg.ToolWindowGeneration = 1
	if notice := r.syncToolWindow(sess); notice != "" {
		t.Fatalf("flip rebuild announced a deviation: %q", notice)
	}
	if !hasSummary() {
		t.Fatal("flip did not rebuild declarations with summary")
	}
	if sess.ToolWindow.Generation != 1 {
		t.Fatalf("window generation = %d, want 1", sess.ToolWindow.Generation)
	}

	// Frozen again under the new generation.
	reg.Register(windowTestTool{name: "gamma", desc: "third"})
	if notice := r.syncToolWindow(sess); notice == "" {
		t.Fatal("post-flip drift should announce, window must be frozen again")
	}

	// Flip back: rebuilds once more under generation 2.
	r.cfg.ToolWindowGeneration = 2
	if notice := r.syncToolWindow(sess); notice != "" {
		t.Fatalf("flip-back rebuild announced a deviation: %q", notice)
	}
	if sess.ToolWindow.Generation != 2 {
		t.Fatalf("window generation = %d, want 2", sess.ToolWindow.Generation)
	}
}
