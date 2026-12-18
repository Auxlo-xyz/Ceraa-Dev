package compaction

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// Uncompacted sessions in the corpus. A short chat that never folded used
// to be invisible to matching and recall, which is exactly the cross-day
// forgetting phase 3 exists to cure. Each top-level session contributes
// one document: its title and user turns at the memory field weight, the
// discarded-style extract at the lower weight, through the same evidence
// gate, caps, snippet, and usage demotion as compacted entries. The
// asking session never matches its own uncompacted document: it is
// already in context, and matching it would be a noisy loop.

var sessionStoreCache = struct {
	sync.Mutex
	byDir map[string]*sessionstore.Store
}{byDir: map[string]*sessionstore.Store{}}

func storeForDir(dir string) *sessionstore.Store {
	if dir == "" {
		return nil
	}
	sessionStoreCache.Lock()
	defer sessionStoreCache.Unlock()
	if store, ok := sessionStoreCache.byDir[dir]; ok {
		return store
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		return nil
	}
	sessionStoreCache.byDir[dir] = store
	return store
}

// uncompactedStamps lists top-level sessions and their last-write times,
// the invalidation signal for the uncompacted half of the corpus.
func uncompactedStamps(dir string) map[string]time.Time {
	store := storeForDir(dir)
	if store == nil {
		return nil
	}
	ids, err := store.ListTopLevel()
	if err != nil {
		return nil
	}
	out := make(map[string]time.Time, len(ids))
	for _, id := range ids {
		at, err := store.LastModified(id)
		if err != nil {
			continue
		}
		out[id] = at
	}
	return out
}

// uncompactedDoc builds one session's matcher document, or false when the
// session has nothing matchable beyond its compaction checkpoints, which
// the compacted corpus already covers.
func uncompactedDoc(sess *sessionstore.Session, at time.Time) (config.MemoryDoc, bool) {
	if sess == nil || sess.IsSubagent() {
		return config.MemoryDoc{}, false
	}
	var live []sessionstore.Message
	var userTurns []string
	for _, m := range sess.Messages {
		if m.Compaction != nil {
			continue
		}
		live = append(live, m)
		if m.Role == llm.RoleUser {
			text := strings.TrimSpace(StripRelatedMemory(m.Content))
			if text == "" || strings.HasPrefix(text, "[system note]") {
				continue
			}
			if len(text) > 240 {
				text = text[:240]
			}
			userTurns = append(userTurns, strings.Join(strings.Fields(text), " "))
		}
	}
	if len(live) == 0 || len(userTurns) == 0 {
		return config.MemoryDoc{}, false
	}
	memory := strings.Join(userTurns, "\n")
	if title := strings.TrimSpace(sess.Title); title != "" {
		memory = title + "\n" + memory
	}
	if len(memory) > discardedExtractMax {
		memory = memory[:discardedExtractMax]
	}
	return config.MemoryDoc{
		Privacy:     sess.Scope,
		SessionID:   sess.ID,
		At:          at,
		Memory:      memory,
		Discarded:   discardedExtract(live),
		Uncompacted: true,
	}, true
}

func loadUncompactedDoc(dir, id string, at time.Time) (config.MemoryDoc, bool) {
	store := storeForDir(dir)
	if store == nil {
		return config.MemoryDoc{}, false
	}
	sess, err := store.Load(id)
	if err != nil {
		return config.MemoryDoc{}, false
	}
	return uncompactedDoc(sess, at)
}

// SearchUncompacted searches one session's live transcript for recall.
// It is the fallback when the session never compacted: the history exists,
// it just was never folded into an archive entry.
func SearchUncompacted(dir, sessionID, pattern string, opts RecallOptions) (string, bool, error) {
	store := storeForDir(dir)
	if store == nil || !store.Exists(sessionID) {
		return "", false, nil
	}
	expr, err := regexp.Compile("(?i:" + pattern + ")")
	if err != nil {
		return "", false, fmt.Errorf("bad pattern %q: %v", pattern, err)
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		return "", false, err
	}
	if !config.PrivacyVisible(opts.PrivacyScope, sess.Scope) {
		return "", false, nil
	}
	var b strings.Builder
	hits, skipped := 0, 0
	for _, m := range sess.Messages {
		if hits >= recallHits {
			break
		}
		scanMessageLines(m, func(line string) bool {
			if !expr.MatchString(line) || !opts.roleMatches(line) {
				return true
			}
			if skipped < opts.Skip {
				skipped++
				return true
			}
			fmt.Fprintf(&b, "uncompacted %s: %s\n", sessionID, truncateRecallLine(line))
			hits++
			return hits < recallHits
		})
	}
	if hits == 0 {
		return "No match in the stored history.", true, nil
	}
	return strings.TrimSpace(b.String()), true, nil
}

// OpenUncompacted renders one live transcript whole, capped like an
// opened archive entry.
func OpenUncompacted(dir, sessionID string) (string, bool, error) {
	return OpenUncompactedScoped(dir, sessionID, config.PrivacyOwner)
}

// OpenUncompactedScoped is OpenUncompacted bounded to sessions visible
// from runScope.
func OpenUncompactedScoped(dir, sessionID, runScope string) (string, bool, error) {
	store := storeForDir(dir)
	if store == nil || !store.Exists(sessionID) {
		return "", false, nil
	}
	sess, err := store.Load(sessionID)
	if err != nil {
		return "", false, err
	}
	if !config.PrivacyVisible(runScope, sess.Scope) {
		return "", false, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "session %s (uncompacted, %d messages):\n", sessionID, len(sess.Messages))
	capped := false
	for _, m := range sess.Messages {
		if capped {
			break
		}
		scanMessageLines(m, func(line string) bool {
			b.WriteString(line)
			b.WriteByte('\n')
			if b.Len() >= recallOpenChars {
				b.WriteString("[capped: narrow with search instead of opening whole]")
				capped = true
				return false
			}
			return true
		})
	}
	return strings.TrimSpace(b.String()), true, nil
}
