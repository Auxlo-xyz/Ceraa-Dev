// Package agentnote carries pending system notifications into the agent's
// transcript. A background watcher (the disk guard, the update helper) writes
// a note file; the next agent run drains the directory and appends each note
// to the session it is about to use.
//
// The round trip through a file is deliberate. A store write from outside the
// turn would be clobbered by the run's own save, because the runner holds its
// loaded copy in memory for the whole run and writes it back at the end. A
// system-prompt splice would rewrite the cached prefix and cost a full cache
// miss on every note. A note file has neither problem: the runner alone
// touches the transcript, and the note enters at the tail, before the turn's
// user message, so the prefix above it stays byte-identical.
package agentnote

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/internal/paths"
)

// Note is one pending notification.
type Note struct {
	Kind string    `json:"kind"`
	Body string    `json:"body"`
	At   time.Time `json:"at"`
}

// DrainLimit caps how many notes one run consumes. A stuck writer must not be
// able to balloon a transcript; anything past the cap is consumed and dropped,
// the same way the restart notice consumes garbage so it cannot greet again.
const DrainLimit = 10

// Dir is where pending notes wait. Under the data directory, beside the
// restart notice it shares the pattern with.
func Dir() string {
	return filepath.Join(paths.DataDir(), "agent-notes")
}

// Write queues a note. Atomic: temp file plus rename, so a crash mid-write
// leaves no torn note for the next run to choke on.
func Write(kind, body string) error {
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("agent note: empty body")
	}
	if strings.Contains(kind, "/") || strings.Contains(kind, "\\") {
		return fmt.Errorf("agent note: bad kind %q", kind)
	}
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return fmt.Errorf("agent note: mkdir: %w", err)
	}
	payload, err := json.Marshal(Note{Kind: kind, Body: body, At: time.Now().UTC()})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(Dir(), ".note-*.tmp")
	if err != nil {
		return fmt.Errorf("agent note: temp: %w", err)
	}
	name := f.Name()
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, filepath.Join(Dir(), fmt.Sprintf("%d-%s.json", time.Now().UnixNano(), kind)))
}

// Remove drops every queued note of one kind that has not drained yet. A
// watcher that resolved its own alert (the disk recovered before the agent's
// next run) cancels its note instead of spending that turn on a stale one.
func Remove(kind string) {
	if strings.Contains(kind, "/") || strings.Contains(kind, "\\") {
		return
	}
	entries, err := os.ReadDir(Dir())
	if err != nil {
		return
	}
	suffix := "-" + kind + ".json"
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		_ = os.Remove(filepath.Join(Dir(), e.Name()))
	}
}

// Drain returns every pending note, oldest first, and consumes them. Garbage
// is consumed too: a note that survives would greet every later run. Called
// once per run, at transcript assembly, before the user message lands.
func Drain() []Note {
	entries, err := os.ReadDir(Dir())
	if err != nil {
		return nil
	}
	var notes []Note
	var consumed []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(Dir(), name)
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var n Note
		if json.Unmarshal(raw, &n) != nil || strings.TrimSpace(n.Body) == "" {
			_ = os.Remove(path)
			continue
		}
		notes = append(notes, n)
		consumed = append(consumed, path)
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].At.Before(notes[j].At) })
	if len(notes) > DrainLimit {
		notes = notes[:DrainLimit]
	}
	for _, path := range consumed {
		_ = os.Remove(path)
	}
	return notes
}
