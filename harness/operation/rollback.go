package operation

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ceraa/harness/snapshot"
	"ceraa/internal/envs"
	"ceraa/internal/paths"
)

// The mutation journal turns the pre-write snapshots into something a run can
// roll back. Every write, edit and batch edit already captures the file's
// previous content into sessions/.snapshots; the journal records which
// capture belongs to which mutation, in order, so a boundary can be drawn at
// a goal checkpoint and a rollback can restore everything mutated since it.
//
// A journal line is tab-separated:
//
//	<unixnano> \t <snap file name> \t <path> \t capture | boundary
//
// A boundary closes the rollback window: RollbackRecent restores only the
// mutations recorded after the newest boundary, each to the content it had
// when the window opened.
const (
	journalName        = "journal.log"
	journalMaxCaptures = 512
	snapshotOrphanAge  = 48 * time.Hour
)

func snapshotDir() (string, error) {
	dir := envs.Get("SESSION_FILE")
	if dir == "" {
		dir = paths.SessionDir()
	}
	return paths.SnapshotDir(dir), nil
}

// captureForRollback captures a file's previous content and records the
// capture in the journal. It stays non-fatal exactly as the raw capture was:
// a missed snapshot only narrows what a later rollback can restore, it never
// blocks the write the caller asked for.
func captureForRollback(path string, sessionIDs ...string) {
	if strings.ContainsAny(path, "\t\n\r") {
		return // a tab or newline would forge journal fields
	}
	dir, err := snapshotDir()
	if err != nil {
		return
	}
	store, err := snapshot.New(dir)
	if err != nil {
		return
	}
	sessionID := ""
	if len(sessionIDs) > 0 {
		sessionID = sessionIDs[0]
	}
	entry, file, err := store.CaptureNamedForSession(path, sessionID)
	if err != nil {
		return
	}
	_ = appendJournal(dir, journalLine{At: entry.Timestamp.UnixNano(), File: file, Path: entry.Path, SessionID: sessionID, Kind: journalCapture})
}

// MarkRollbackBoundary draws a rollback boundary: the workspace state at this
// moment is what a later RollbackRecent restores to. The goal tools call it
// after a saved checkpoint, and the runner calls it when a run starts, so a
// thrash trip rolls a run back to the goal boundary or run start it grew out
// of.
func MarkRollbackBoundary() error {
	return MarkRollbackBoundaryForSession("")
}

// MarkRollbackBoundaryForSession draws the boundary for one session only.
// The journal is shared by every session on the install, so an unscoped
// boundary let one session's run start (or thrash rollback) reach into
// another session's captures and restore its files.
func MarkRollbackBoundaryForSession(sessionID string) error {
	dir, err := snapshotDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	return appendJournal(dir, journalLine{At: time.Now().UnixNano(), SessionID: sessionID, Kind: journalBoundary})
}

// RollbackRecent restores every file mutated after the newest boundary to the
// content it had when that boundary was drawn, newest mutation first, then
// draws a fresh boundary so a later rollback cannot replay the same restores.
// It reports the paths it actually restored; a path whose capture is gone or
// unreadable is skipped and left out of the report.
func RollbackRecent() ([]string, error) {
	return RollbackRecentForSession("")
}

// RollbackRecentForSession is RollbackRecent bounded to one session's
// captures after that session's newest boundary. A named session with
// no boundary rolls back nothing rather than reaching across the whole
// journal; the empty session keeps the legacy unscoped behaviour for
// captures taken before session stamps existed.
func RollbackRecentForSession(sessionID string) ([]string, error) {
	dir, err := snapshotDir()
	if err != nil {
		return nil, err
	}
	lines, err := readJournal(dir)
	if err != nil {
		return nil, err
	}
	start := 0
	if sessionID != "" {
		start = -1
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Kind == journalBoundary && lines[i].SessionID == sessionID {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return nil, nil
	}
	// The first capture after the boundary is the pre-mutation content, so
	// it is the one that restores the file. Later captures for the same path
	// would restore only that edit's predecessor.
	first := map[string]journalLine{}
	var order []string
	for _, line := range lines[start:] {
		if line.Kind != journalCapture || line.SessionID != sessionID {
			continue
		}
		if _, seen := first[line.Path]; !seen {
			first[line.Path] = line
			order = append(order, line.Path)
		}
	}
	if len(order) == 0 {
		return nil, nil
	}
	store, err := snapshot.New(dir)
	if err != nil {
		return nil, err
	}
	var restored []string
	for i := len(order) - 1; i >= 0; i-- {
		line := first[order[i]]
		// The journal is untrusted input on read-back: the capture file
		// must be a plain .snap name inside the snapshot dir, and the
		// entry inside it must name the same path and session the
		// journal line does. Anything else is a planted restore.
		if filepath.Base(line.File) != line.File || !strings.HasSuffix(line.File, ".snap") {
			continue
		}
		entry, err := readSnapshotEntry(filepath.Join(dir, line.File))
		if err != nil {
			continue
		}
		if entry.Path != line.Path || entry.SessionID != line.SessionID {
			continue
		}
		if err := store.Revert(entry); err != nil {
			continue
		}
		restored = append(restored, entry.Path)
	}
	_ = appendJournal(dir, journalLine{At: time.Now().UnixNano(), SessionID: sessionID, Kind: journalBoundary})
	return restored, nil
}

// CaptureForTest journals a capture like the write and edit tools do. It is
// for tests and for callers outside the mutation paths that still want their
// pre-write state on the rollback record.
func CaptureForTest(path string) {
	captureForRollback(path)
}

// MarkWorkspaceVerified stamps the moment a verification command last
// passed. The goal completion gate reads it against LastMutationAt: a goal
// cannot complete while the workspace has been edited past the last verified
// pass.
func MarkWorkspaceVerified() error {
	dir, err := snapshotDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, verifyStampName), []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0o600)
}

// LastVerifiedAt reports when the newest verify stamp was written, or zero
// when none is on file.
func LastVerifiedAt() time.Time {
	dir, err := snapshotDir()
	if err != nil {
		return time.Time{}
	}
	data, err := os.ReadFile(filepath.Join(dir, verifyStampName))
	if err != nil {
		return time.Time{}
	}
	nanos, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

const verifyStampName = "verify.stamp"

// LastMutationAt reports when the newest journaled capture was taken, or zero
// when the journal holds none. The goal completion gate reads it as "the
// workspace was mutated after the last verified pass".
func LastMutationAt() time.Time {
	dir, err := snapshotDir()
	if err != nil {
		return time.Time{}
	}
	lines, err := readJournal(dir)
	if err != nil {
		return time.Time{}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Kind == journalCapture {
			return time.Unix(0, lines[i].At)
		}
	}
	return time.Time{}
}

const (
	journalCapture  = "capture"
	journalBoundary = "boundary"
)

type journalLine struct {
	At        int64
	File      string
	Path      string
	SessionID string
	Kind      string
}

func readJournal(dir string) ([]journalLine, error) {
	f, err := os.Open(filepath.Join(dir, journalName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var lines []journalLine
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		parts := strings.Split(sc.Text(), "\t")
		if len(parts) < 2 {
			continue
		}
		line := journalLine{Kind: parts[len(parts)-1]}
		if n, err := fmt.Sscanf(parts[0], "%d", &line.At); n == 1 && err == nil {
			// parsed
		}
		if len(parts) >= 3 {
			line.File = parts[1]
			line.Path = parts[2]
		}
		if len(parts) >= 5 {
			line.SessionID = parts[3]
		}
		lines = append(lines, line)
	}
	return lines, nil
}

func appendJournal(dir string, line journalLine) error {
	f, err := os.OpenFile(filepath.Join(dir, journalName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	fmt.Fprintf(f, "%d\t%s\t%s\t%s\t%s\n", line.At, line.File, line.Path, line.SessionID, line.Kind)
	return f.Close()
}

// pruneJournal keeps the journal and the snapshot files it stands for from
// growing without bound: the box this runs on is short on disk, and a journal
// that only ever appends would eat it. When captures pass the cap the oldest
// records leave the journal and their snapshot files go with them.
func pruneJournal(dir string) {
	lines, err := readJournal(dir)
	if err != nil {
		return
	}
	captures := 0
	for _, line := range lines {
		if line.Kind == journalCapture {
			captures++
		}
	}
	if captures <= journalMaxCaptures {
		return
	}
	// Walk from the oldest end, dropping lines until the capture count fits.
	drop := captures - journalMaxCaptures
	cut := 0
	removed := map[string]bool{}
	for i := 0; i < len(lines) && drop > 0; i++ {
		if lines[i].Kind != journalCapture {
			continue
		}
		if lines[i].File != "" {
			removed[lines[i].File] = true
		}
		drop--
		cut = i + 1
	}
	kept := lines[cut:]
	// Snap files the trimmed journal no longer names, older than the orphan
	// age, are deletable history: they predate the journal window.
	cutoff := time.Now().Add(-snapshotOrphanAge)
	matches, _ := filepath.Glob(filepath.Join(dir, "*.snap"))
	for _, match := range matches {
		name := filepath.Base(match)
		if keptNames(kept)[name] {
			continue
		}
		info, err := os.Stat(match)
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if filepath.Base(match) == name {
			_ = os.Remove(match)
		}
	}
	var b strings.Builder
	for _, line := range kept {
		fmt.Fprintf(&b, "%d\t%s\t%s\t%s\t%s\n", line.At, line.File, line.Path, line.SessionID, line.Kind)
	}
	_ = os.WriteFile(filepath.Join(dir, journalName), []byte(b.String()), 0o600)
}

func keptNames(lines []journalLine) map[string]bool {
	names := map[string]bool{}
	for _, line := range lines {
		if line.File != "" {
			names[line.File] = true
		}
	}
	return names
}

func readSnapshotEntry(path string) (*snapshot.Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entry snapshot.Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, err
	}
	return &entry, nil
}
