// Package proactivity is the wiring seam for the follow-through loop:
// it resolves where the registry lives, honours the owner's off switch,
// and renders the two read surfaces other packages inject (the rhythm
// digest lines and the session-context block). The registry itself
// lives in harness/followthrough and stays self contained; everything
// that needs to find it comes through here so the env names and the
// default path are spelled exactly once.
//
// CERAA_PROACTIVITY=off disables the whole loop: no registration, no
// digest lines, no session injection. CERAA_FOLLOWTHROUGH_FILE
// overrides the registry path; the default is
// <data dir>/followthrough.json.
package proactivity

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ceraa/harness/followthrough"
	"ceraa/internal/envs"
	"ceraa/internal/paths"
)

// Enabled reports whether the follow-through loop may run at all.
func Enabled() bool {
	return !strings.EqualFold(strings.TrimSpace(envs.Get("PROACTIVITY")), "off")
}

// RegistryPath is where the follow-through registry lives.
func RegistryPath() string {
	if p := strings.TrimSpace(envs.Get("FOLLOWTHROUGH_FILE")); p != "" {
		return p
	}
	return filepath.Join(paths.DataDir(), "followthrough.json")
}

// Store opens the registry with the design defaults. Callers check
// Enabled first; opening the store itself writes nothing.
func Store() *followthrough.Store {
	return followthrough.NewStore(RegistryPath(), followthrough.DefaultPolicy())
}

// DigestLines renders one rhythm kind's follow-through block as plain
// lines (section titles included) for the metrics draft builder, which
// must not import the registry. Owner scope only: the rhythm delivers
// to the owner and group commitments never enter it. Items already
// notified about their current evidence are deduped through their
// notified fingerprints. An empty result renders nothing, and every
// failure is silent: a digest must never break because the registry
// is unavailable.
func DigestLines(kind string, now time.Time) []string {
	if !Enabled() {
		return nil
	}
	digestKind := followthrough.DigestKind(strings.TrimSpace(kind))
	switch digestKind {
	case followthrough.DigestMorning, followthrough.DigestEvening, followthrough.DigestMistake:
	default:
		digestKind = followthrough.DigestMorning
	}
	store := Store()
	items, err := store.ListItems(followthrough.ScopeOwner)
	if err != nil || len(items) == 0 {
		return nil
	}
	decisions, err := store.ListDecisions(followthrough.ScopeOwner)
	if err != nil {
		decisions = nil
	}
	alreadySent := map[string]bool{}
	for _, it := range items {
		if it.LastNotifiedPrint != "" {
			alreadySent[it.LastNotifiedPrint] = true
		}
		for _, print := range it.NotifiedFingerprints {
			alreadySent[print] = true
		}
	}
	digest := store.Policy().BuildDigest(digestKind, items, decisions, now, alreadySent)
	if digest.Text == "" {
		return nil
	}
	return strings.Split(digest.Text, "\n")
}

// SessionContext renders the capped open-commitments block for one
// session in one scope, for injection past the cache seam. The caller
// passes a resolved scope; none and shared scopes see nothing, and an
// empty result means inject nothing. Failures are silent for the same
// reason as DigestLines: prompt assembly never breaks on the registry.
func SessionContext(scope, sessionID string) string {
	if !Enabled() {
		return ""
	}
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == followthrough.ScopeNone || scope == followthrough.ScopeShared {
		return ""
	}
	// The registry is re-read and re-sorted per step without this.
	// The render depends only on the registry bytes, scope and
	// session, so it caches under the file stamp; a registry write
	// moves the stamp and the next step re-renders.
	path := RegistryPath()
	if info, err := os.Stat(path); err == nil {
		key := fmt.Sprintf("%s|%d|%d|%s|%s", path, info.ModTime().UnixNano(), info.Size(), scope, sessionID)
		sessionContextMu.Lock()
		cached, ok := sessionContextCache[key]
		sessionContextMu.Unlock()
		if ok {
			return cached
		}
		rendered := renderSessionContext(scope, sessionID)
		sessionContextMu.Lock()
		if len(sessionContextCache) > 8 {
			sessionContextCache = map[string]string{}
		}
		sessionContextCache[key] = rendered
		sessionContextMu.Unlock()
		return rendered
	}
	return renderSessionContext(scope, sessionID)
}

var (
	sessionContextMu    sync.Mutex
	sessionContextCache = map[string]string{}
)

func renderSessionContext(scope, sessionID string) string {
	store := Store()
	items, err := store.ListItems(scope)
	if err != nil || len(items) == 0 {
		return ""
	}
	return store.Policy().SessionContext(items, scope, sessionID)
}

// RegisterSubagent records a background child as a watched commitment so
// its absence has an owner: completion closes it, failure or restart
// loss surfaces through the watcher instead of vanishing. Scope is the
// parent run's resolved privacy scope; none and shared register nothing.
func RegisterSubagent(scope, sessionID, taskID, description string) {
	if !Enabled() || taskID == "" {
		return
	}
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == followthrough.ScopeNone || scope == followthrough.ScopeShared {
		return
	}
	title := strings.TrimSpace(description)
	if title == "" {
		title = "Background work"
	}
	_, _, _ = Store().UpsertBySource(followthrough.Item{
		OwnerScope:     scope,
		SessionID:      sessionID,
		Title:          title,
		SourceKind:     followthrough.SourceSubagent,
		SourceID:       taskID,
		State:          followthrough.StateWatching,
		WatchKind:      followthrough.WatchTaskState,
		WatchTarget:    taskID,
		AuthorityLevel: followthrough.AuthorityPrepare,
		PrepareHint:    "work out what that background work was doing and what to do next",
	})
}

// backgroundLossSummary says in plain words how background work ended
// early, never the raw state name.
func backgroundLossSummary(state string) string {
	switch state {
	case "failed":
		return "That background work failed before it finished."
	case "stopped":
		return "That background work was stopped before it finished."
	case "interrupted":
		return "That background work was cut off before it finished."
	default:
		return "That background work ended before it finished."
	}
}

// CompleteSubagent closes the watched commitment for a finished child.
// A failed or stopped child stays open as failed work for the watcher
// to escalate once; a completed one closes silently.
func CompleteSubagent(scope, taskID, state string) {
	if !Enabled() || taskID == "" {
		return
	}
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == followthrough.ScopeNone || scope == followthrough.ScopeShared {
		return
	}
	store := Store()
	items, err := store.ListItems(scope)
	if err != nil {
		return
	}
	for _, it := range items {
		if it.SourceKind != followthrough.SourceSubagent || it.SourceID != taskID || !it.Open() {
			continue
		}
		if state == "completed" {
			_, _ = store.Transition(it.ID, followthrough.StateDone, "subagent", "that background work finished")
		} else {
			_, _ = store.UpdateItem(it.ID, "subagent", func(cur *followthrough.Item) error {
				cur.BlockerKind = followthrough.BlockerFailedWork
				cur.BlockerSummary = backgroundLossSummary(state)
				cur.NextCheckAt = time.Now()
				return nil
			})
		}
	}
}
