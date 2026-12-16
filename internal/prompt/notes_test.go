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

// Skills and docs paths hardcoded one machine layout while config.SkillsDir
// and featuredocs.DefaultDir resolve per install, the same drift the notes
// placeholder fixed. The shipped source carries placeholders, not literals.
func TestPromptNamesTheSkillsAndDocsDirsTheCodeReads(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "skills")
	docsDir := filepath.Join(t.TempDir(), "docs")
	t.Setenv("CERAA_SKILLS_DIR", skillsDir)
	t.Setenv("CERAA_FEATURE_DOCS_DIR", docsDir)
	resolved := load()
	if !strings.Contains(resolved, skillsDir) {
		t.Errorf("the loaded prompt does not name SkillsDir %q", skillsDir)
	}
	if !strings.Contains(resolved, docsDir) {
		t.Errorf("the loaded prompt does not name the feature docs dir %q", docsDir)
	}
	source := string(sourceprompt.System)
	for _, placeholder := range []string{"{{SKILLS_DIR}}", "{{DOCS_DIR}}"} {
		if !strings.Contains(source, placeholder) {
			t.Errorf("the shipped prompt does not carry the %s placeholder", placeholder)
		}
	}
	for _, literal := range []string{"/workspace/ceraa/skills", "/workspace/ceraa/docs", "/workspace/ceraa/anomis"} {
		if strings.Contains(source, literal) {
			t.Errorf("the shipped prompt still hardcodes %q", literal)
		}
	}
}
