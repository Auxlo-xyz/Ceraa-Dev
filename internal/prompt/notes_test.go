package prompt

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/internal/config"
	sourceprompt "ceraa/prompt"
)

// TestPromptNamesTheNotesDirTheCodeReads pins the agreement between the
// prompt and config.NotesDir. The prompt used to hardcode the legacy
// /workspace/ceraa/notes while NotesDir prefers the data-dir location once
// it exists, so notes the model wrote on the prompt's say-so could land
// where note matching never looks. The placeholder resolves from NotesDir
// itself, and this test fails if either side drifts back to a literal.
func TestPromptNamesTheNotesDirTheCodeReads(t *testing.T) {
	notesDir := filepath.Join(t.TempDir(), "notes")
	t.Setenv("CERAA_NOTES_DIR", notesDir)
	if got := config.NotesDir(); got != notesDir {
		t.Fatalf("NotesDir() = %q, want the override %q", got, notesDir)
	}

	resolved := load()
	if !strings.Contains(resolved, notesDir) {
		t.Errorf("the loaded prompt does not name NotesDir %q", notesDir)
	}
	if strings.Contains(resolved, "{{NOTES_DIR}}") {
		t.Error("the loaded prompt still contains the notes placeholder")
	}
	if strings.Contains(resolved, config.DefaultNotesDir) {
		t.Errorf("the loaded prompt still names the legacy notes path %q while NotesDir is %q",
			config.DefaultNotesDir, notesDir)
	}

	// The shipped source carries the placeholder, not a literal path, so a
	// future edit cannot reintroduce the disagreement in the text alone.
	if !strings.Contains(string(sourceprompt.System), "{{NOTES_DIR}}") {
		t.Error("the shipped prompt does not carry the {{NOTES_DIR}} placeholder")
	}
	if strings.Contains(string(sourceprompt.System), config.DefaultNotesDir) {
		t.Errorf("the shipped prompt hardcodes the legacy notes path %q", config.DefaultNotesDir)
	}
}
