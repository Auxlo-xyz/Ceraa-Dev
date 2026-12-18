package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/internal/atomicfile"
	"ceraa/internal/paths"
	"gopkg.in/yaml.v3"
)

// DefaultNotesDir is the legacy notes location from before notes derived
// from the data dir. It is used only when it exists and the modern
// location does not, so existing installs keep their notes.
const DefaultNotesDir = "/workspace/ceraa/notes"

// NotesDir returns the directory operational notes are read from and persisted
// to. CERAA_NOTES_DIR overrides it for isolated tests or custom layouts.
func NotesDir() string {
	if dir := strings.TrimSpace(os.Getenv("CERAA_NOTES_DIR")); dir != "" {
		return dir
	}
	modern := filepath.Join(paths.DataDir(), "notes")
	if _, err := os.Stat(modern); err == nil {
		return modern
	}
	if _, err := os.Stat(DefaultNotesDir); err == nil {
		return DefaultNotesDir
	}
	return modern
}

// NoteWorkDir normalizes a workspace path into its concise project directory
// name, returning empty when the path is blank or has no distinct base name.
func NoteWorkDir(workDir string) string {
	trimmed := strings.TrimSpace(workDir)
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		return ""
	}
	base := filepath.Base(trimmed)
	if base == "." || base == "/" || base == "" {
		return ""
	}
	return base
}

// NoteSlug picks a filesystem-safe note name from the workspace directory name,
// falling back to the provided label (such as a session id) when workDir is empty.
func NoteSlug(workDir, fallback string) string {
	raw := NoteWorkDir(workDir)
	if raw == "" {
		raw = strings.TrimSpace(fallback)
	}
	return sanitizeNoteSlug(raw)
}

func sanitizeNoteSlug(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-._")
	if slug == "" {
		return "general"
	}
	return slug
}

// NoteUpdate describes durable findings to merge into a Markdown note without
// overwriting custom prose or duplicating entries that already exist on disk.
type NoteUpdate struct {
	About     string
	WorkDir   string
	Tags      []string
	UpdatedAt time.Time
	// Privacy is the privacy scope the update belongs to. Empty is
	// owner. An update whose privacy differs from the note already at
	// the slug lands in a partitioned file, never merged into it.
	Privacy   string
	Decisions []string
	Facts     []string
}

type noteFrontmatter struct {
	About     string   `yaml:"about,omitempty"`
	WorkDir   string   `yaml:"workdir,omitempty"`
	Tags      []string `yaml:"tags,omitempty"`
	UpdatedAt string   `yaml:"updated_at,omitempty"`
	Privacy   string   `yaml:"privacy,omitempty"`
}

const (
	noteHeadingDecisions = "## Decisions & Invariants"
	noteHeadingFacts     = "## Operational Notes"
	noteMaxAutoBullets   = 50
)

var notesWriteMu sync.Mutex

// NotePrivacy reads a note file's privacy stamp. A missing file or a
// note without frontmatter privacy reads as owner, the legacy default.
func NotePrivacy(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return PrivacyOwner
	}
	if fm, _, ok := splitNoteFrontmatter(string(raw)); ok {
		return NormalizePrivacy(fm.Privacy)
	}
	return PrivacyOwner
}

// UpsertNote creates or updates dir/<slug>.md atomically, appending only new
// decisions/invariants and operational facts not already present in the file.
// An update whose candidate lines already exist (or are empty) is a no-op so
// existing note mtimes and frontmatter are left untouched.
func UpsertNote(dir, slug string, update NoteUpdate) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	decisions := cleanNoteItems(update.Decisions)
	facts := cleanNoteItems(update.Facts)
	if len(decisions) == 0 && len(facts) == 0 {
		return nil
	}
	slug = sanitizeNoteSlug(slug)
	privacy := NormalizePrivacy(update.Privacy)
	path := filepath.Join(dir, slug+".md")

	notesWriteMu.Lock()
	defer notesWriteMu.Unlock()

	// A note file is one privacy scope. When the slug already holds a
	// different scope's note, this update partitions to a suffixed file
	// instead of merging group facts into the owner's note, or the
	// reverse. The suffix is a hash of the scope, stable per group.
	if raw, err := os.ReadFile(path); err == nil {
		if fm, _, ok := splitNoteFrontmatter(string(raw)); !ok || NormalizePrivacy(fm.Privacy) != privacy {
			sum := sha256.Sum256([]byte(privacy))
			slug = slug + "--" + hex.EncodeToString(sum[:4])
			path = filepath.Join(dir, slug+".md")
		}
	}

	var fm noteFrontmatter
	body := ""
	existed := false
	if raw, err := os.ReadFile(path); err == nil {
		existed = true
		var ok bool
		fm, body, ok = splitNoteFrontmatter(string(raw))
		if !ok {
			body = string(raw)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	seen := existingNoteItemKeys(body)
	var newDecisions []string
	for _, item := range decisions {
		k := normalizeNoteKey(item)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		newDecisions = append(newDecisions, "- "+item)
	}
	var newFacts []string
	for _, item := range facts {
		k := normalizeNoteKey(item)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		newFacts = append(newFacts, "- "+item)
	}
	if existed && len(newDecisions) == 0 && len(newFacts) == 0 {
		return nil
	}
	if !existed && len(newDecisions) == 0 && len(newFacts) == 0 {
		return nil
	}

	if strings.TrimSpace(fm.About) == "" && strings.TrimSpace(update.About) != "" {
		fm.About = clipSingleLine(update.About, 160)
	}
	if strings.TrimSpace(fm.WorkDir) == "" && strings.TrimSpace(update.WorkDir) != "" {
		fm.WorkDir = strings.TrimSpace(update.WorkDir)
	}
	fm.Tags = mergeNoteTags(fm.Tags, update.Tags)
	ts := update.UpdatedAt
	if ts.IsZero() {
		ts = time.Now()
	}
	fm.UpdatedAt = ts.UTC().Format("2006-01-02")
	if privacy != PrivacyOwner {
		fm.Privacy = privacy
	}

	updatedBody := strings.TrimSpace(body)
	if updatedBody == "" {
		updatedBody = "# " + slug
	}
	if len(newDecisions) > 0 {
		updatedBody = appendNoteSectionBullets(updatedBody, noteHeadingDecisions, newDecisions, noteMaxAutoBullets)
	}
	if len(newFacts) > 0 {
		updatedBody = appendNoteSectionBullets(updatedBody, noteHeadingFacts, newFacts, noteMaxAutoBullets)
	}

	rendered, err := renderNoteFile(fm, updatedBody)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return atomicfile.Write(path, rendered, 0o644)
}

func splitNoteFrontmatter(content string) (noteFrontmatter, string, bool) {
	var fm noteFrontmatter
	if !strings.HasPrefix(content, "---\n") {
		return fm, content, false
	}
	rest := content[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return fm, content, false
	}
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return noteFrontmatter{}, content, false
	}
	after := rest[end+4:]
	after = strings.TrimPrefix(after, "\r")
	after = strings.TrimPrefix(after, "\n")
	return fm, after, true
}

func renderNoteFile(fm noteFrontmatter, body string) ([]byte, error) {
	headerBytes, err := yaml.Marshal(&fm)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("---\n")
	b.Write(headerBytes)
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(body))
	b.WriteByte('\n')
	return []byte(b.String()), nil
}

func cleanNoteItems(items []string) []string {
	var out []string
	for _, raw := range items {
		line := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
		line = strings.TrimSpace(strings.TrimLeft(line, "-*•"))
		if line == "" || isTrivialNoteLine(line) {
			continue
		}
		if runes := []rune(line); len(runes) > 320 {
			line = strings.TrimSpace(string(runes[:317])) + "..."
		}
		out = append(out, line)
	}
	return out
}

func isTrivialNoteLine(line string) bool {
	low := strings.ToLower(strings.TrimRight(strings.TrimSpace(line), ".!:"))
	switch low {
	case "", "none", "n/a", "na", "nothing", "nil", "no errors", "no blockers", "no decisions":
		return true
	}
	if strings.HasPrefix(low, "recorded (tool log") {
		return true
	}
	return false
}

func normalizeNoteKey(line string) string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "- ")
	line = strings.TrimPrefix(line, "* ")
	line = strings.ReplaceAll(line, "**", "")
	line = strings.Join(strings.Fields(strings.ToLower(line)), " ")
	return strings.TrimRight(line, ".")
}

func existingNoteItemKeys(body string) map[string]bool {
	keys := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if k := normalizeNoteKey(trimmed); k != "" {
			keys[k] = true
		}
	}
	return keys
}

func mergeNoteTags(existing, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	for _, t := range existing {
		add(t)
	}
	for _, t := range extra {
		add(t)
	}
	return out
}

func clipSingleLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max-3])) + "..."
}

// appendNoteSectionBullets adds bullets to an existing H2 section (case-insensitive)
// or creates the section at the bottom, capping trailing bullet count while
// preserving unrelated sections verbatim.
func appendNoteSectionBullets(body, heading string, bullets []string, capBullets int) string {
	lines := strings.Split(body, "\n")
	targetNorm := strings.ToLower(strings.TrimSpace(heading))
	secStart := -1
	secEnd := len(lines)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			if secStart < 0 {
				if strings.ToLower(trimmed) == targetNorm {
					secStart = i
				}
			} else {
				secEnd = i
				break
			}
		}
	}
	if secStart < 0 {
		if len(bullets) > capBullets {
			bullets = bullets[len(bullets)-capBullets:]
		}
		var b strings.Builder
		b.WriteString(strings.TrimRight(body, "\n"))
		b.WriteString("\n\n")
		b.WriteString(heading)
		b.WriteString("\n")
		b.WriteString(strings.Join(bullets, "\n"))
		return b.String()
	}

	before := append([]string(nil), lines[:secStart+1]...)
	sectionLines := append([]string(nil), lines[secStart+1:secEnd]...)
	after := append([]string(nil), lines[secEnd:]...)

	for len(sectionLines) > 0 && strings.TrimSpace(sectionLines[len(sectionLines)-1]) == "" {
		sectionLines = sectionLines[:len(sectionLines)-1]
	}
	sectionLines = append(sectionLines, bullets...)
	if capBullets > 0 {
		bulletIdx := make([]int, 0, len(sectionLines))
		for i, l := range sectionLines {
			if strings.HasPrefix(strings.TrimSpace(l), "- ") {
				bulletIdx = append(bulletIdx, i)
			}
		}
		if excess := len(bulletIdx) - capBullets; excess > 0 {
			drop := map[int]bool{}
			for i := 0; i < excess; i++ {
				drop[bulletIdx[i]] = true
			}
			trimmedSec := make([]string, 0, len(sectionLines)-excess)
			for i, l := range sectionLines {
				if !drop[i] {
					trimmedSec = append(trimmedSec, l)
				}
			}
			sectionLines = trimmedSec
		}
	}
	if len(after) > 0 {
		sectionLines = append(sectionLines, "")
	}

	out := make([]string, 0, len(before)+len(sectionLines)+len(after))
	out = append(out, before...)
	out = append(out, sectionLines...)
	out = append(out, after...)
	return strings.TrimSpace(strings.Join(out, "\n"))
}
