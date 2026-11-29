package tool

import (
	"strings"
	"testing"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/sessionstore"
)

// The ledger tool reads every recorded directive word for word, oldest
// first, with its source and stamp; the block's elision has no echo here.
func TestRunDirectivesReadsTheWholeLedger(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := &sessionstore.Session{ID: "s", Directives: []sessionstore.Directive{
		{At: time.Date(2026, 11, 29, 14, 3, 0, 0, time.UTC), Text: "never push without a test run", Source: "steer"},
		{Text: "always build locally, never through CI", Source: "turn"},
	}}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	got, err := runDirectives(operation.Spec{Args: map[string]any{
		"sessionstore_dir": store.Dir(),
		"session_id":       "s",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Standing directives on this session's ledger (2") {
		t.Fatalf("count missing: %q", got)
	}
	if !strings.Contains(got, "[1] never push without a test run (steer 2026-11-29 14:03 UTC)") ||
		!strings.Contains(got, "[2] always build locally, never through CI (turn)") {
		t.Fatalf("entries wrong: %q", got)
	}
}

func TestRunDirectivesEmptyLedger(t *testing.T) {
	store, err := sessionstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&sessionstore.Session{ID: "empty"}); err != nil {
		t.Fatal(err)
	}
	got, err := runDirectives(operation.Spec{Args: map[string]any{
		"sessionstore_dir": store.Dir(),
		"session_id":       "empty",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "No standing directives") {
		t.Fatalf("empty ledger read back as entries: %q", got)
	}
}
