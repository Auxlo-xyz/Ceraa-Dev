package config

import (
	"ceraa/internal/envs"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/harness/redact"
	"ceraa/internal/atomicfile"
	"ceraa/internal/paths"
	"ceraa/internal/sessiontombstone"
	"gopkg.in/yaml.v3"
)

// DefaultNotesDir is the legacy notes location from before notes derived
// from the data dir. It is used only when it exists and the modern
// location does not, so existing installs keep their notes.
const DefaultNotesDir = "/workspace/ceraa/notes"

// NotesDir returns the directory operational notes are read from and persisted
// to. CERAA_NOTES_DIR overrides it for isolated tests or custom layouts.
func NotesDir() string {
	if dir := strings.TrimSpace(envs.Raw("CERAA_NOTES_DIR")); dir != "" {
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
	Privacy string
	// SessionID is the session this update was learned from. It is
	// recorded per bullet in the provenance sidecar so cascade delete
	// can remove exactly this session's contribution.
	SessionID string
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
	if update.SessionID != "" && (sessiontombstone.Is(sessiontombstone.Path(dir), update.SessionID) || sessiontombstone.Is(sessiontombstone.Path(filepath.Dir(dir)), update.SessionID)) {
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
		// The bullet already exists; this session still contributed
		// it, and provenance must say so or deleting the first
		// contributor would erase a shared fact.
		return recordNoteProvenance(dir, filepath.Base(path), update.SessionID, decisions, facts)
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := atomicfile.Write(path, rendered, 0o600); err != nil {
		return err
	}
	return recordNoteProvenance(dir, filepath.Base(path), update.SessionID, decisions, facts)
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
		line := redact.SecretsInText(strings.Join(strings.Fields(strings.TrimSpace(raw)), " "))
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

// noteProvenanceFile is the sidecar recording which sessions contributed
// each note bullet. Bullets merge into shared Markdown, so provenance
// cannot live in the note itself without polluting what the model
// reads. Keys are "<file>\x00<normalized bullet>", plus "<file>\x00@file"
// for the file-level contributors behind the frontmatter.
const noteProvenanceFile = ".provenance.json"

func loadNoteProvenance(dir string) map[string][]string {
	out := map[string][]string{}
	raw, err := os.ReadFile(filepath.Join(dir, noteProvenanceFile))
	if err != nil {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string][]string{}
	}
	return out
}

func saveNoteProvenance(dir string, prov map[string][]string) error {
	path := filepath.Join(dir, noteProvenanceFile)
	if len(prov) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(prov)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, raw, 0o600)
}

func recordNoteProvenance(dir, file, sessionID string, decisions, facts []string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	prov := loadNoteProvenance(dir)
	add := func(key string) {
		for _, id := range prov[key] {
			if id == sessionID {
				return
			}
		}
		prov[key] = append(prov[key], sessionID)
	}
	add(file + "\x00@file")
	for _, item := range append(append([]string{}, decisions...), facts...) {
		if k := normalizeNoteKey(item); k != "" {
			add(file + "\x00" + k)
		}
	}
	return saveNoteProvenance(dir, prov)
}

// DeleteNotesForSessions removes note bullets contributed only by the
// deleted sessions. A bullet another session also contributed stays,
// losing only the deleted provenance. Frontmatter learned solely from
// a deleted session is scrubbed. Bullets with no provenance predate
// tracking and cannot be attributed, so they stay.
func DeleteNotesForSessions(dir string, sessionIDs []string) (int, error) {
	deleted := map[string]bool{}
	for _, id := range sessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			deleted[id] = true
		}
	}
	if len(deleted) == 0 || strings.TrimSpace(dir) == "" {
		return 0, nil
	}
	notesWriteMu.Lock()
	defer notesWriteMu.Unlock()
	prov := loadNoteProvenance(dir)
	if len(prov) == 0 {
		return 0, nil
	}
	removeBullets := map[string]map[string]bool{}
	scrubFrontmatter := map[string]bool{}
	changed := false
	for key, sessions := range prov {
		file, bullet, ok := strings.Cut(key, "\x00")
		if !ok {
			continue
		}
		var kept []string
		for _, id := range sessions {
			if !deleted[id] {
				kept = append(kept, id)
			}
		}
		if len(kept) == len(sessions) {
			continue
		}
		changed = true
		if len(kept) > 0 {
			prov[key] = kept
			continue
		}
		delete(prov, key)
		if bullet == "@file" {
			scrubFrontmatter[file] = true
			continue
		}
		if removeBullets[file] == nil {
			removeBullets[file] = map[string]bool{}
		}
		removeBullets[file][bullet] = true
	}
	if !changed {
		return 0, nil
	}
	removed := 0
	files := map[string]bool{}
	for file := range removeBullets {
		files[file] = true
	}
	for file := range scrubFrontmatter {
		files[file] = true
	}
	for file := range files {
		if filepath.Base(file) != file {
			continue
		}
		path := filepath.Join(dir, file)
		raw, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, err
		}
		fm, body, ok := splitNoteFrontmatter(string(raw))
		if !ok {
			body = string(raw)
		}
		var keptLines []string
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if (strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ")) && removeBullets[file][normalizeNoteKey(trimmed)] {
				removed++
				continue
			}
			keptLines = append(keptLines, line)
		}
		body = strings.TrimSpace(strings.Join(keptLines, "\n"))
		body = dropEmptyNoteSections(body)
		meaningful := false
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				meaningful = true
			}
		}
		if !meaningful {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return removed, err
			}
			continue
		}
		if scrubFrontmatter[file] {
			fm.About = ""
			fm.WorkDir = ""
			fm.Tags = nil
		}
		rendered, err := renderNoteFile(fm, body)
		if err != nil {
			return removed, err
		}
		if err := atomicfile.Write(path, rendered, 0o600); err != nil {
			return removed, err
		}
	}
	if err := saveNoteProvenance(dir, prov); err != nil {
		return removed, err
	}
	invalidateNoteCache(dir)
	return removed, nil
}

// dropEmptyNoteSections removes the auto section headings when no
// bullet remains under them, so a scrubbed note does not keep orphan
// headings.
func dropEmptyNoteSections(body string) string {
	lines := strings.Split(body, "\n")
	var out []string
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == noteHeadingDecisions || trimmed == noteHeadingFacts {
			hasBullet := false
			for _, next := range lines[i+1:] {
				t := strings.TrimSpace(next)
				if strings.HasPrefix(t, "## ") {
					break
				}
				if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
					hasBullet = true
					break
				}
			}
			if !hasBullet {
				continue
			}
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
