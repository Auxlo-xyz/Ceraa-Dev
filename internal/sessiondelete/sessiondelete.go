package sessiondelete

// Cascade delete: removing a session removes everything derived from
// it, so deleted content cannot come back through recall, related
// memory injection, notes, claims, goals, scheduled jobs, child
// sessions, snapshots, spooled tool output, or shell state.
//
// Snapshots are deleted only when stamped with the session. Legacy
// captures, note bullets, and claims with no provenance cannot be
// attributed to a session, so they are retained rather than deleting
// another session's undo history or shared facts on a guess.
//
// Every delete surface (Telegram, mini app, CLI) goes through Delete
// so the behavior cannot drift between them.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ceraa/harness/compaction"
	"ceraa/harness/goal"
	"ceraa/harness/primitives"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
	"ceraa/harness/snapshot"
	"ceraa/internal/config"
	"ceraa/internal/paths"
	"ceraa/internal/sessiontombstone"
)

// Options names the stores a cascade touches. Empty paths resolve to
// the configured defaults.
type Options struct {
	Store         *sessionstore.Store
	SchedulerFile string
	ClaimsFile    string
	NotesDir      string
}

func (o Options) withDefaults() Options {
	if o.SchedulerFile == "" {
		o.SchedulerFile = filepath.Join(paths.DataDir(), "scheduler.json")
	}
	if o.ClaimsFile == "" {
		o.ClaimsFile = config.ClaimsFile()
	}
	if o.NotesDir == "" {
		o.NotesDir = config.NotesDir()
	}
	return o
}

// Plan returns the session ids a cascade delete of root would remove:
// root plus every descendant child session, by ParentID and by the
// subagent id shape for children recorded before ParentID existed.
func Plan(store *sessionstore.Store, root string) ([]string, error) {
	root = strings.TrimSpace(root)
	if root == "" || filepath.Base(root) != root || root == "." || root == ".." {
		return nil, fmt.Errorf("invalid session id %q", root)
	}
	ids, err := store.List()
	if err != nil {
		return nil, err
	}
	parent := map[string]string{}
	for _, id := range ids {
		if sess, err := store.Load(id); err == nil && sess.ParentID != "" {
			parent[id] = sess.ParentID
		} else if p := subagentParent(id); p != "" {
			parent[id] = p
		}
	}
	included := map[string]bool{root: true}
	for changed := true; changed; {
		changed = false
		for id, p := range parent {
			if included[p] && !included[id] {
				included[id] = true
				changed = true
			}
		}
	}
	out := make([]string, 0, len(included))
	for id := range included {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func subagentParent(id string) string {
	if !sessionstore.IsSubagentID(id) {
		return ""
	}
	i := strings.LastIndex(id, "-sub-")
	if i <= 0 {
		return ""
	}
	return id[:i]
}

// Delete cascade-deletes root and returns every session id removed.
// It refuses while any of those sessions has a run in flight: the run
// would recreate the record on its next save. Derived stores are
// scrubbed before the session records, so a failure leaves the session
// visible and the delete retryable. Tombstones land first so async
// note and claim writers cannot resurrect derived memory mid-delete.
func Delete(opts Options, root string) ([]string, error) {
	opts = opts.withDefaults()
	if opts.Store == nil {
		return nil, fmt.Errorf("session store is required")
	}
	ids, err := Plan(opts.Store, root)
	if err != nil {
		return nil, err
	}
	var releases []func()
	releaseAll := func() {
		for _, release := range releases {
			release()
		}
	}
	for _, id := range ids {
		release, err := opts.Store.TryAcquireRun(id)
		if err != nil {
			releaseAll()
			return nil, fmt.Errorf("session %s is running; stop it before deleting", id)
		}
		releases = append(releases, release)
	}
	defer releaseAll()

	sessionDir := opts.Store.Dir()
	tombstoneDirs := []string{
		filepath.Join(sessionDir, ".state"),
		filepath.Dir(opts.ClaimsFile),
		opts.NotesDir,
		filepath.Dir(opts.NotesDir),
		filepath.Dir(opts.SchedulerFile),
	}
	for _, id := range ids {
		for _, dir := range tombstoneDirs {
			if err := sessiontombstone.Mark(sessiontombstone.Path(dir), id); err != nil {
				return nil, fmt.Errorf("tombstone session %s: %w", id, err)
			}
		}
	}

	if jobs, err := scheduler.New(opts.SchedulerFile); err == nil {
		if _, err := jobs.RemoveBySessionIDs(ids); err != nil {
			return nil, fmt.Errorf("delete scheduled jobs: %w", err)
		}
	} else {
		return nil, fmt.Errorf("open scheduler: %w", err)
	}
	if _, err := config.ScrubClaimsForSessions(opts.ClaimsFile, ids); err != nil {
		return nil, fmt.Errorf("scrub claims: %w", err)
	}
	if _, err := config.DeleteNotesForSessions(opts.NotesDir, ids); err != nil {
		return nil, fmt.Errorf("scrub notes: %w", err)
	}
	goalStore, err := goal.New(sessionDir)
	if err != nil {
		return nil, fmt.Errorf("open goal store: %w", err)
	}
	for _, id := range ids {
		if err := compaction.DeleteMemory(sessionDir, id); err != nil {
			return nil, fmt.Errorf("delete memory for %s: %w", id, err)
		}
		if err := goalStore.Clear(goal.SessionKey(id)); err != nil {
			return nil, fmt.Errorf("delete goal for %s: %w", id, err)
		}
		if err := goalStore.Clear(id); err != nil {
			return nil, fmt.Errorf("delete goal for %s: %w", id, err)
		}
		primitives.ForgetShellState(id)
		toolOutput := filepath.Join(sessionDir, ".state", "tool-output", sessiontombstone.Key(id))
		if err := os.RemoveAll(toolOutput); err != nil {
			return nil, fmt.Errorf("delete tool output for %s: %w", id, err)
		}
	}
	if _, err := snapshot.DeleteForSessions(paths.SnapshotDir(sessionDir), ids); err != nil {
		return nil, fmt.Errorf("delete snapshots: %w", err)
	}

	// Children first, root last, so an interrupted delete never leaves
	// orphaned children behind a missing parent.
	ordered := append([]string{}, ids...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i] == root {
			return false
		}
		if ordered[j] == root {
			return true
		}
		return ordered[i] < ordered[j]
	})
	for _, id := range ordered {
		if err := opts.Store.Delete(id); err != nil {
			return nil, fmt.Errorf("delete session %s: %w", id, err)
		}
	}
	return ids, nil
}

// ClearTombstones lifts the deleted-session tombstones for ids that
// are being recreated, such as a bundle import restoring a session
// that was deleted on this install.
func ClearTombstones(opts Options, ids []string) {
	opts = opts.withDefaults()
	dirs := []string{
		filepath.Dir(opts.ClaimsFile),
		opts.NotesDir,
		filepath.Dir(opts.NotesDir),
		filepath.Dir(opts.SchedulerFile),
	}
	if opts.Store != nil {
		dirs = append(dirs, filepath.Join(opts.Store.Dir(), ".state"))
	}
	for _, id := range ids {
		for _, dir := range dirs {
			_ = sessiontombstone.Clear(sessiontombstone.Path(dir), id)
		}
	}
}
