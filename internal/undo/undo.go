// Package undo is a small journal of the files a CLI mutation is about to
// change, so the last change can be put back.
//
// It is deliberately not a general version control system: each snapshot is a
// copy of a handful of state files (config.json, the secret store) taken just
// before a command rewrites them, kept newest-first and capped. Restoring is
// all-or-nothing per snapshot.
package undo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// maxSnapshots caps the journal. These are small JSON files, but an unbounded
// journal in a data directory is the same leak as the unpruned edit snapshots.
// Snapshots can hold secret-store and config copies, so the cap is small
// and maxAge bounds how long any copy survives: undo is for the change you
// just made, not an archive of every credential state the install passed
// through.
const maxSnapshots = 10

// maxAge is the retention window for one snapshot.
const maxAge = 7 * 24 * time.Hour

// File is one saved file. Existed is false for a path that did not exist
// before the mutation, so restoring can delete it again.
type File struct {
	Path    string `json:"path"`
	Backup  string `json:"backup"`
	Existed bool   `json:"existed"`
}

// Snapshot is one mutation's saved state.
type Snapshot struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"created_at"`
	Files     []File    `json:"files"`
}

// dir is the journal under a data directory.
func dir(dataDir string) string { return filepath.Join(dataDir, "undo") }

// Take saves each path as it is now and returns the snapshot id. A path that
// does not exist is recorded as absent rather than skipped: restoring must be
// able to remove a file the mutation created.
func Take(dataDir, label string, paths ...string) (string, error) {
	now := time.Now().UTC()
	id := now.Format("20060102T150405.000000000Z") + "-" + slug(label)
	if err := os.MkdirAll(dir(dataDir), 0o700); err != nil {
		return "", fmt.Errorf("create undo journal: %w", err)
	}
	_ = os.Chmod(dir(dataDir), 0o700)
	root := filepath.Join(dir(dataDir), id)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create undo snapshot: %w", err)
	}
	snap := Snapshot{ID: id, Label: label, CreatedAt: now}
	for i, path := range paths {
		abs, err := scopedPath(dataDir, path)
		if err != nil {
			_ = os.RemoveAll(root)
			return "", err
		}
		path = abs
		entry := File{Path: path, Backup: fmt.Sprintf("%02d-%s", i, filepath.Base(path))}
		if info, lerr := os.Lstat(path); lerr == nil && !info.Mode().IsRegular() {
			_ = os.RemoveAll(root)
			return "", fmt.Errorf("refusing to snapshot non-regular file %s", path)
		}
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			entry.Existed = true
			if err := os.WriteFile(filepath.Join(root, entry.Backup), data, 0o600); err != nil {
				return "", fmt.Errorf("save %s for undo: %w", path, err)
			}
		case os.IsNotExist(err):
			// Recorded as absent; nothing to copy.
		default:
			return "", fmt.Errorf("read %s for undo: %w", path, err)
		}
		snap.Files = append(snap.Files, entry)
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), raw, 0o600); err != nil {
		return "", fmt.Errorf("write undo manifest: %w", err)
	}
	prune(dir(dataDir))
	return id, nil
}

// List returns the snapshots, newest first.
func List(dataDir string) ([]Snapshot, error) {
	prune(dir(dataDir))
	entries, err := os.ReadDir(dir(dataDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		snap, err := read(filepath.Join(dir(dataDir), entry.Name()))
		if err != nil {
			continue // a half-written snapshot is not worth failing the list over
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Restore puts the newest snapshot back (or the one with id) and removes it
// from the journal. It returns the snapshot it restored.
func Restore(dataDir, id string) (Snapshot, error) {
	list, err := List(dataDir)
	if err != nil {
		return Snapshot{}, err
	}
	if len(list) == 0 {
		return Snapshot{}, fmt.Errorf("nothing to undo")
	}
	target := list[0]
	if id != "" {
		found := false
		for _, snap := range list {
			if snap.ID == id {
				target, found = snap, true
				break
			}
		}
		if !found {
			return Snapshot{}, fmt.Errorf("no undo snapshot %q", id)
		}
	}
	if filepath.Base(target.ID) != target.ID || target.ID == "." || target.ID == ".." {
		return Snapshot{}, fmt.Errorf("invalid undo snapshot id %q", target.ID)
	}
	// The manifest is untrusted input on read-back: every path it names
	// must stay inside the data directory and every backup must be a
	// plain file inside the snapshot, or a planted manifest turns undo
	// into an arbitrary write/delete.
	for _, file := range target.Files {
		if _, err := scopedPath(dataDir, file.Path); err != nil {
			return Snapshot{}, err
		}
		if filepath.Base(file.Backup) != file.Backup || file.Backup == "." || file.Backup == ".." {
			return Snapshot{}, fmt.Errorf("invalid undo backup name %q", file.Backup)
		}
	}
	root := filepath.Join(dir(dataDir), target.ID)
	for _, file := range target.Files {
		if !file.Existed {
			if info, err := os.Lstat(file.Path); err == nil && info.IsDir() {
				return Snapshot{}, fmt.Errorf("refusing to remove directory %s", file.Path)
			}
			if err := os.Remove(file.Path); err != nil && !os.IsNotExist(err) {
				return Snapshot{}, fmt.Errorf("remove %s: %w", file.Path, err)
			}
			continue
		}
		backup := filepath.Join(root, file.Backup)
		if info, err := os.Lstat(backup); err != nil || !info.Mode().IsRegular() {
			return Snapshot{}, fmt.Errorf("read saved %s: backup is not a regular file", file.Path)
		}
		data, err := os.ReadFile(backup)
		if err != nil {
			return Snapshot{}, fmt.Errorf("read saved %s: %w", file.Path, err)
		}
		if err := writePrivate(file.Path, data); err != nil {
			return Snapshot{}, fmt.Errorf("restore %s: %w", file.Path, err)
		}
	}
	if err := os.RemoveAll(root); err != nil {
		return Snapshot{}, fmt.Errorf("clear restored snapshot: %w", err)
	}
	return target, nil
}

// read loads one snapshot directory.
func read(root string) (Snapshot, error) {
	raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

// prune keeps the newest maxSnapshots and drops anything older than
// maxAge, by manifest time when readable and directory time otherwise.
func prune(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		at := time.Time{}
		if snap, rerr := read(filepath.Join(root, entry.Name())); rerr == nil {
			at = snap.CreatedAt
		}
		if at.IsZero() {
			if info, ierr := entry.Info(); ierr == nil {
				at = info.ModTime()
			}
		}
		if !at.IsZero() && at.Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(root, entry.Name()))
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names) // the id starts with a sortable timestamp
	for len(names) > maxSnapshots {
		_ = os.RemoveAll(filepath.Join(root, names[0]))
		names = names[1:]
	}
}

// Delete removes one snapshot without restoring it. The secret migration
// uses it to scrub the plaintext copy it took once the move is verified.
func Delete(dataDir, id string) error {
	if filepath.Base(id) != id || id == "." || id == ".." || id == "" {
		return fmt.Errorf("invalid undo snapshot id %q", id)
	}
	return os.RemoveAll(filepath.Join(dir(dataDir), id))
}

// scopedPath resolves path and requires it to stay inside dataDir, with
// symlinks on the existing parent resolved so a link cannot carry the
// target out of the data tree.
func scopedPath(dataDir, path string) (string, error) {
	base, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(base); rerr == nil {
		base = resolved
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(abs)
	if resolved, rerr := filepath.EvalSymlinks(parent); rerr == nil {
		abs = filepath.Join(resolved, filepath.Base(abs))
	}
	rel, err := filepath.Rel(base, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("undo path %s is outside the data directory", path)
	}
	return abs, nil
}

// writePrivate replaces path by rename at 0600, never following a
// symlink planted at the target.
func writePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ceraa-undo-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// slug makes a label safe for a directory name.
func slug(label string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(label) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_':
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "change"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}
