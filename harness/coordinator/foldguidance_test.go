package coordinator

import (
	"strings"
	"testing"
	"time"

	"ceraa/harness/instruction"
	"ceraa/harness/sessionstore"
)

// The post-fold note restates the active ledger verbatim, drops superseded
// entries, and must read as harness-written: the directive scanner skips
// synthetic turns, and recording this note as the user's words would make it
// its own standing directive.
func TestFoldDirectiveGuidance(t *testing.T) {
	if got := foldDirectiveGuidance(nil); got != "" {
		t.Fatalf("no directives must produce no note, got %q", got)
	}
	entries := []sessionstore.Directive{
		{Text: "never push without a test run", At: time.Date(2026, 12, 3, 14, 41, 0, 0, time.UTC)},
		{Text: "superseded rule", SupersededAt: time.Now()},
	}
	got := foldDirectiveGuidance(entries)
	if !strings.Contains(got, "never push without a test run") {
		t.Errorf("active directive missing: %q", got)
	}
	if strings.Contains(got, "superseded rule") {
		t.Errorf("superseded directive leaked: %q", got)
	}
	if !instruction.IsSyntheticUserTurn(got) {
		t.Error("the note must be flagged synthetic so the directive scanner skips it")
	}
}
