package coordinator

import (
	"testing"

	"ceraa/internal/config"
)

// A Runner built without an explicit notes dir still lands on the
// configured default, so goal notes are never silently disabled by an
// unwired construction path.
func TestNotesDirFallsBackToTheConfiguredDefault(t *testing.T) {
	r := &Runner{}
	if got, want := r.notesDir(), config.NotesDir(); got != want {
		t.Fatalf("notesDir = %q, want the configured default %q", got, want)
	}
}
