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
const maxSnapshots = 50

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
	root := filepath.Join(dir(dataDir), id)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create undo snapshot: %w", err)
	}
	snap := Snapshot{ID: id, Label: label, CreatedAt: now}
	for i, path := range paths {
		entry := File{Path: path, Backup: fmt.Sprintf("%02d-%s", i, filepath.Base(path))}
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
	entries, err := os.ReadDir(dir(dataDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, entry := range entries {
		if !entry.IsDir() {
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
	root := filepath.Join(dir(dataDir), target.ID)
	for _, file := range target.Files {
		if !file.Existed {
			if err := os.Remove(file.Path); err != nil && !os.IsNotExist(err) {
				return Snapshot{}, fmt.Errorf("remove %s: %w", file.Path, err)
			}
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, file.Backup))
		if err != nil {
			return Snapshot{}, fmt.Errorf("read saved %s: %w", file.Path, err)
		}
		if err := os.WriteFile(file.Path, data, 0o600); err != nil {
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

// prune keeps the newest maxSnapshots.
func prune(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names) // the id starts with a sortable timestamp
	for len(names) > maxSnapshots {
		_ = os.RemoveAll(filepath.Join(root, names[0]))
		names = names[1:]
	}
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
