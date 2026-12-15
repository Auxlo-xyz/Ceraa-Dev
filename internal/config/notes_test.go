package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNotesDirDefaultAndEnvOverride(t *testing.T) {
	// The modern data-dir location wins once it exists. Asserting the legacy
	// path unconditionally only passed on machines where the legacy
	// directory happened to exist and the modern one did not.
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	t.Setenv("CERAA_NOTES_DIR", "")
	modern := filepath.Join(home, "notes")
	if err := os.MkdirAll(modern, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := NotesDir(); got != modern {
		t.Fatalf("NotesDir() = %q, want %q", got, modern)
	}
	custom := filepath.Join(t.TempDir(), "notes")
	t.Setenv("CERAA_NOTES_DIR", custom)
	if got := NotesDir(); got != custom {
		t.Fatalf("NotesDir() = %q, want %q", got, custom)
	}
}

func TestNoteSlug(t *testing.T) {
	cases := []struct {
		workDir  string
		fallback string
		want     string
	}{
		{"/workspace/ceraa/workspace/Streamleap Studio", "tg-1", "streamleap-studio"},
		{"", "tg-123", "tg-123"},
		{".", "sess/abc", "sess-abc"},
		{"/", "", "general"},
	}
	for _, tc := range cases {
		if got := NoteSlug(tc.workDir, tc.fallback); got != tc.want {
			t.Errorf("NoteSlug(%q, %q) = %q, want %q", tc.workDir, tc.fallback, got, tc.want)
		}
	}
}

func TestUpsertNoteDeduplicatesAndPreservesCustomSections(t *testing.T) {
	dir := t.TempDir()
	seed := `---
about: Custom author summary
workdir: myapp
tags:
  - deploy
updated_at: 2026-11-20
---

# myapp

## Custom Runbook
- Never run wrangler outside subproject directory.
`
	notePath := filepath.Join(dir, "myapp.md")
	if err := os.WriteFile(notePath, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	err := UpsertNote(dir, "myapp", NoteUpdate{
		About:     "Should not overwrite existing about",
		WorkDir:   "myapp",
		Tags:      []string{"deploy", "cloudflare"},
		UpdatedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
		Decisions: []string{"**Use D1 for queries** (rejected: KV scans): Indexed lookups stay bounded."},
		Facts: []string{
			"Never run wrangler outside subproject directory.",
			"Run bun install in workers/api before deploy.",
		},
	})
	if err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}

	raw, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "about: Custom author summary") {
		t.Fatalf("lost existing frontmatter about:\n%s", text)
	}
	if !strings.Contains(text, "cloudflare") {
		t.Fatalf("missing merged tag:\n%s", text)
	}
	if !strings.Contains(text, "## Custom Runbook") {
		t.Fatalf("lost custom section:\n%s", text)
	}
	if strings.Count(text, "Never run wrangler outside subproject directory.") != 1 {
		t.Fatalf("duplicated existing bullet:\n%s", text)
	}
	if !strings.Contains(text, "Use D1 for queries") || !strings.Contains(text, "Run bun install in workers/api before deploy.") {
		t.Fatalf("missing newly added bullets:\n%s", text)
	}

	// Re-applying identical facts must be a no-op so mtime/content stays untouched.
	infoBefore, err := os.Stat(notePath)
	if err != nil {
		t.Fatal(err)
	}
	err = UpsertNote(dir, "myapp", NoteUpdate{
		UpdatedAt: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		Decisions: []string{"Use D1 for queries (rejected: KV scans): Indexed lookups stay bounded."},
		Facts:     []string{"Run bun install in workers/api before deploy."},
	})
	if err != nil {
		t.Fatalf("repeat UpsertNote: %v", err)
	}
	infoAfter, err := os.Stat(notePath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) || infoAfter.Size() != infoBefore.Size() {
		t.Fatalf("no-op upsert rewrote file: before=%v/%d after=%v/%d", infoBefore.ModTime(), infoBefore.Size(), infoAfter.ModTime(), infoAfter.Size())
	}
}

func TestLoadNoteDocsCachesAndReloadsOnEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alpha.md")
	if err := os.WriteFile(path, []byte("---\nabout: Alpha build notes\nworkdir: alpha\ntags:\n  - vite\nupdated_at: 2026-11-28\n---\n\n# alpha\n- Use bun run build.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docs := LoadNoteDocsFrom(dir)
	if len(docs) != 1 {
		t.Fatalf("loaded %d docs, want 1", len(docs))
	}
	if docs[0].Slug != "alpha" || docs[0].About != "Alpha build notes" || docs[0].WorkDir != "alpha" {
		t.Fatalf("unexpected doc metadata: %+v", docs[0])
	}

	// Plain markdown without frontmatter also loads cleanly.
	plain := filepath.Join(dir, "plain.md")
	if err := os.WriteFile(plain, []byte("# Plain Service\n\nRestart systemd unit after cert renewal.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docs = LoadNoteDocsFrom(dir)
	if len(docs) != 2 {
		t.Fatalf("loaded %d docs after adding plain.md, want 2", len(docs))
	}
	if docs[1].Slug != "plain" || docs[1].About != "Plain Service" {
		t.Fatalf("unexpected plain doc: %+v", docs[1])
	}
}

func TestMatchNotesRanksRelevantNotesAndStaysSilentOnMiss(t *testing.T) {
	dir := t.TempDir()
	if err := UpsertNote(dir, "streamleap", NoteUpdate{
		About:     "Streamleap Studio Cloudflare Pages deploy and D1 setup",
		WorkDir:   "streamleap-studio",
		Tags:      []string{"cloudflare", "wrangler", "d1"},
		UpdatedAt: time.Now(),
		Decisions: []string{"**Store thumbnails in R2** (rejected: D1 blobs): Keeps SQLite pages lean."},
		Facts:     []string{"Run bun install inside workers/api before npx wrangler deploy."},
	}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertNote(dir, "audio-bot", NoteUpdate{
		About:     "Telegram voice transcription pipeline with ffmpeg",
		WorkDir:   "audio-bot",
		Tags:      []string{"ffmpeg", "telegram"},
		UpdatedAt: time.Now(),
		Facts:     []string{"Convert ogg opus to 16kHz mono wav before whisper."},
	}); err != nil {
		t.Fatal(err)
	}

	hits := MatchNotes(dir, MemoryQuery{
		Primary: "why is wrangler deploy failing on streamleap",
		WorkDir: "streamleap-studio",
	})
	if len(hits) == 0 {
		t.Fatal("expected note match for wrangler deploy on streamleap")
	}
	if hits[0].Note.Slug != "streamleap" {
		t.Fatalf("top hit = %q, want streamleap", hits[0].Note.Slug)
	}
	if !strings.Contains(strings.ToLower(hits[0].Topic), "wrangler") && !strings.Contains(strings.ToLower(hits[0].Topic), "streamleap") {
		t.Fatalf("unexpected topic: %q", hits[0].Topic)
	}

	miss := MatchNotes(dir, MemoryQuery{Primary: "quantum annealing matrix solver"})
	if len(miss) != 0 {
		t.Fatalf("expected no matches for unrelated query, got %+v", miss)
	}
}
