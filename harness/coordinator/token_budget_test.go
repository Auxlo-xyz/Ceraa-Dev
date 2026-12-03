package coordinator

import (
	"strings"
	"testing"
)

// One 64th of a small window tightens the per-result ceiling below the char
// cap: a 200k-token window shares out ~3k tokens per result, a 64k-token
// window ~1k, so a heavy run cannot stack near-cap results onto a small
// window.
func TestFormatOutputTokenCeilingTightensWithTheWindow(t *testing.T) {
	r := &Runner{cfg: RunnerConfig{MaxToolResultChars: 12000, ContextLimit: 64000, ToolOutputDir: t.TempDir()}}
	trimmed := r.formatOutput("run1", "call1", "other", strings.Repeat("x", 5000), true)
	if len(trimmed) > 5000 {
		t.Fatalf("small-window ceiling not applied: %d chars", len(trimmed))
	}
	whole := r.formatOutput("run1", "call2", "other", strings.Repeat("x", 4000), true)
	if whole != strings.Repeat("x", 4000) {
		t.Fatalf("a result inside the ceiling should pass whole, got %d chars", len(whole))
	}
}
