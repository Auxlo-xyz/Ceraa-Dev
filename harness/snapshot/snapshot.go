package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Snapshot maps to soraacode agent/core/src/session/snapshot.ts + revert.ts
// Captures file state before write for undo

type Entry struct {
	Path string `json:"path"`
	// SessionID is the session whose mutation captured this file, so
	// cascade delete can remove its captures. Empty is a legacy capture
	// that cannot be attributed and is retained.
	SessionID string    `json:"session_id,omitempty"`
	Hash      string    `json:"hash"`
	Content   []byte    `json:"content,omitempty"`
	Timestamp time.Time `json:"timestamp"`
	Exists    bool      `json:"exists"`
}

type Store struct {
	mu  sync.Mutex
	dir string
}

// DefaultMaxAge is how long a captured snapshot is kept before a sweep may
// remove it. Undo and rollback are recent-work tools: a day-old capture is
// history, and without a window the directory grows without bound.
const DefaultMaxAge = 24 * time.Hour

// MaxAgeFromEnv is the retention window: CERAA_SNAPSHOT_MAX_AGE as a duration,
// 24h by default. A zero or negative value disables pruning; an unparsable one
// falls back to the default rather than keeping everything forever.
func MaxAgeFromEnv() time.Duration {
	raw := os.Getenv("CERAA_SNAPSHOT_MAX_AGE")
	if raw == "" {
		return DefaultMaxAge
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return DefaultMaxAge
	}
	if d <= 0 {
		return 0
	}
	return d
}

// The automatic sweep is rate-limited: captures happen per edited file, and a
// directory walk on every one would be quadratic over a long run. The interval
// is a variable so tests can reset it.
var (
	pruneMu       sync.Mutex
	lastPrune     time.Time
	pruneInterval = time.Hour
)

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	s.pruneIfDue(MaxAgeFromEnv())
	return s, nil
}

func (s *Store) pruneIfDue(maxAge time.Duration) {
	if maxAge <= 0 {
		return
	}
	pruneMu.Lock()
	defer pruneMu.Unlock()
	if time.Since(lastPrune) < pruneInterval {
		return
	}
	lastPrune = time.Now()
	_, _ = s.Prune(maxAge)
}

// Prune removes snapshots older than maxAge and returns how many went. A
// non-positive window disables it. Removal is best effort: a file that cannot
// be removed is kept, and a lost snapshot only narrows what a later rollback
// can restore, so the caller never has to handle its failure.
func (s *Store) Prune(maxAge time.Duration) (int, error) {
	if maxAge <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	matches, err := filepath.Glob(filepath.Join(s.dir, "*.snap"))
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if os.Remove(match) == nil {
			removed++
		}
	}
	return removed, nil
}

// Capture saves current file state before mutation
func (s *Store) Capture(path string) (*Entry, error) {
	entry, _, err := s.CaptureNamed(path)
	return entry, err
}

// CaptureNamed captures the file's current state and also returns the name of
// the snapshot file it was written to, so a journal can record which capture
// belongs to which mutation. Capture is the same work with the name discarded.
func (s *Store) CaptureNamed(path string) (*Entry, string, error) {
	return s.CaptureNamedForSession(path, "")
}

// CaptureNamedForSession is CaptureNamed stamped with the mutating
// session for cascade delete.
func (s *Store) CaptureNamedForSession(path, sessionID string) (*Entry, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(abs)
	exists := err == nil
	var hash string
	if exists {
		h := sha256.Sum256(data)
		hash = hex.EncodeToString(h[:])
	}
	entry := &Entry{
		Path:      abs,
		SessionID: sessionID,
		Hash:      hash,
		Content:   data,
		Timestamp: time.Now(),
		Exists:    exists,
	}
	name := fmt.Sprintf("%s-%d.snap", filepath.Base(abs), time.Now().UnixNano())
	encoded, err := json.Marshal(entry)
	if err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(filepath.Join(s.dir, name), encoded, 0o600); err != nil {
		return nil, "", err
	}
	return entry, name, nil
}

// Revert restores file to entry state
func (s *Store) Revert(entry *Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !entry.Exists {
		if err := os.Remove(entry.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if dir := filepath.Dir(entry.Path); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	return os.WriteFile(entry.Path, entry.Content, 0o644)
}

func (s *Store) Latest(path string) (*Entry, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	matches, err := s.List()
	if err != nil {
		return nil, err
	}
	// Stat first and read newest file first, stopping at the first snapshot
	// that names the path. Reading and decoding every snapshot to sort them
	// pinned each file's full content for one lookup; a snapshot file is
	// written once, so its mtime orders the same way its timestamp does.
	type candidate struct {
		path string
		mod  time.Time
	}
	cands := make([]candidate, 0, len(matches))
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil {
			continue
		}
		cands = append(cands, candidate{path: match, mod: info.ModTime()})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	for _, cand := range cands {
		data, err := os.ReadFile(cand.path)
		if err != nil {
			continue
		}
		var entry Entry
		if json.Unmarshal(data, &entry) != nil {
			continue
		}
		entryAbs, err := filepath.Abs(entry.Path)
		if err == nil && entryAbs == abs {
			return &entry, nil
		}
	}
	return nil, fmt.Errorf("no snapshot found for %s", abs)
}

func (s *Store) RevertLatest(path string) (*Entry, error) {
	entry, err := s.Latest(path)
	if err != nil {
		return nil, err
	}
	if err := s.Revert(entry); err != nil {
		return nil, err
	}
	return entry, nil
}

// List returns recent snapshots
func (s *Store) List() ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(s.dir, "*.snap"))
	if err != nil {
		return nil, err
	}
	return matches, nil
}

func (s *Store) Entries() ([]Entry, error) {
	matches, err := s.List()
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(matches))
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		var entry Entry
		if json.Unmarshal(data, &entry) == nil {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Timestamp.After(entries[j].Timestamp) })
	return entries, nil
}

// DeleteForSessions removes snapshot captures taken by the deleted
// sessions and their rollback journal lines. Legacy captures with no
// session stamp cannot be attributed and stay: they are workspace
// undo history, and deleting another session's undo would be worse.
func DeleteForSessions(dir string, sessionIDs []string) (int, error) {
	deleted := map[string]bool{}
	for _, id := range sessionIDs {
		if id = strings.TrimSpace(id); id != "" {
			deleted[id] = true
		}
	}
	if len(deleted) == 0 || strings.TrimSpace(dir) == "" {
		return 0, nil
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.snap"))
	if err != nil {
		return 0, err
	}
	removed := 0
	removedFiles := map[string]bool{}
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			continue
		}
		var entry Entry
		if json.Unmarshal(data, &entry) != nil || !deleted[entry.SessionID] {
			continue
		}
		if err := os.Remove(match); err != nil {
			return removed, err
		}
		removedFiles[filepath.Base(match)] = true
		removed++
	}
	journalPath := filepath.Join(dir, "journal.log")
	raw, err := os.ReadFile(journalPath)
	if err != nil {
		if os.IsNotExist(err) {
			return removed, nil
		}
		return removed, err
	}
	var kept []string
	changed := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		drop := false
		if len(parts) >= 2 && removedFiles[parts[1]] {
			drop = true
		}
		if len(parts) >= 5 && deleted[parts[3]] {
			drop = true
		}
		if drop {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	if changed {
		body := ""
		if len(kept) > 0 {
			body = strings.Join(kept, "\n") + "\n"
		}
		if err := os.WriteFile(journalPath, []byte(body), 0o600); err != nil {
			return removed, err
		}
	}
	return removed, nil
}
