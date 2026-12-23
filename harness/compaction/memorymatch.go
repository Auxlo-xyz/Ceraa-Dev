package compaction

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/sessiondb"
	"ceraa/internal/textutil"
)

// The memory matcher's corpus loader. MatchMemories scores a query against
// every stored entry: the fold's memory text at the higher field weight,
// and a compact extract of the discarded chat (user turns, tool names,
// commands, paths) at a lower one, since the nouns a short follow-up names
// often live in what was thrown away.
//
// Each session's summary index lives in a tiny memory-index document in faze, and
// the cache keeps parsed docs per session keyed by mtime: when one session
// compacts, only that session's memory-index is read and the rest are reused
// without touching full Discarded message arrays.

type cachedSessionMemories struct {
	stamp time.Time
	docs  []config.MemoryDoc
}

type memoryCacheEntry struct {
	stamps   map[string]time.Time
	sessions map[string]cachedSessionMemories
	index    *config.MemoryIndex
}

var (
	memoryCacheMu sync.Mutex
	memoryCache   = map[string]memoryCacheEntry{}
)

// memoryStamps reads the memory documents' mtimes, the cheap invalidation
// signal. The ids come from the document list and all write times from one
// metadata range scan, so a message costs two range calls instead of a Get
// per memory. A document that fails to report reads as zero, so its first
// real write always looks like a change.
func memoryStamps(dir string) (map[string]time.Time, []string) {
	ids, err := memoryDocIDs(dir)
	if err != nil || len(ids) == 0 {
		return nil, nil
	}
	sort.Strings(ids)
	stamps, serr := sessiondb.DocStamps(memoryDocNamespace, dir)
	if serr != nil {
		stamps = map[string]time.Time{}
	}
	if lstamps, lserr := sessiondb.DocStamps(legacyMemoryDocNamespace, dir); lserr == nil {
		for id, at := range lstamps {
			// The newest write across both namespaces is the stamp: a
			// fold that landed in the legacy half of a diverged store
			// must still invalidate the cached corpus.
			if current, ok := stamps[id]; !ok || at.After(current) {
				stamps[id] = at
			}
		}
	}
	out := make(map[string]time.Time, len(ids))
	for _, id := range ids {
		out[id] = stamps[id]
	}
	return out, ids
}

// MatchMemories scores the query against every stored memory and every
// uncompacted top-level session. Nil when the store keeps neither.
func MatchMemories(dir string, q config.MemoryQuery) []config.MemoryMatch {
	stamps, ids := memoryStamps(dir)
	if stamps == nil {
		stamps = map[string]time.Time{}
	}
	liveStamps := uncompactedStamps(dir)
	for id, at := range liveStamps {
		stamps["live:"+id] = at
	}
	if len(stamps) == 0 {
		return nil
	}
	memoryCacheMu.Lock()
	cached, ok := memoryCache[dir]
	memoryCacheMu.Unlock()
	// The asking session's live stamp is excluded from invalidation: its
	// uncompacted document never matches itself, so its own write since
	// the last match must not force a rebuild of the whole index on
	// every message. The cached stamps keep the older value, so the
	// next query from a different session still sees the change and
	// rebuilds with the fresh document. Its compacted stamp is not
	// excluded: folded entries from the asking session do match.
	ignore := ""
	if q.CurrentSession != "" {
		ignore = "live:" + q.CurrentSession
	}
	if ok && sameMemoryStampsExcept(cached.stamps, stamps, ignore) {
		if cached.index == nil {
			return nil
		}
		return cached.index.Match(q)
	}
	// Rebuild outside the lock: unchanged sessions are reused verbatim from
	// cached.sessions and only modified or new sessions read memory-index (falling
	// back to ReadMemory only when an memory predates memory-index).
	nextSessions := make(map[string]cachedSessionMemories, len(ids))
	var docs []config.MemoryDoc
	for _, id := range ids {
		stamp := stamps[id]
		if ok && !stamp.IsZero() {
			if prev, exists := cached.sessions[id]; exists && prev.stamp.Equal(stamp) {
				nextSessions[id] = prev
				docs = append(docs, prev.docs...)
				continue
			}
		}
		sessionDocs := loadSessionMemoryDocs(dir, id, stamp)
		nextSessions[id] = cachedSessionMemories{stamp: stamp, docs: sessionDocs}
		docs = append(docs, sessionDocs...)
	}
	for id, stamp := range liveStamps {
		key := "live:" + id
		if ok && !stamp.IsZero() {
			if prev, exists := cached.sessions[key]; exists && prev.stamp.Equal(stamp) {
				nextSessions[key] = prev
				docs = append(docs, prev.docs...)
				continue
			}
		}
		var sessionDocs []config.MemoryDoc
		if doc, found := loadUncompactedDoc(dir, id, stamp); found {
			sessionDocs = []config.MemoryDoc{doc}
		}
		nextSessions[key] = cachedSessionMemories{stamp: stamp, docs: sessionDocs}
		docs = append(docs, sessionDocs...)
	}
	var index *config.MemoryIndex
	if len(docs) > 0 {
		index = config.BuildMemoryIndex(docs)
	}
	memoryCacheMu.Lock()
	memoryCache[dir] = memoryCacheEntry{
		stamps:   stamps,
		sessions: nextSessions,
		index:    index,
	}
	memoryCacheMu.Unlock()
	if index == nil {
		return nil
	}
	return index.Match(q)
}

func loadSessionMemoryDocs(dir, id string, stamp time.Time) []config.MemoryDoc {
	if idx, ok := readMemoryIndex(dir, id); ok {
		docs := make([]config.MemoryDoc, 0, len(idx.Entries))
		for e, entry := range idx.Entries {
			memory := strings.TrimSpace(stripMemoryBoilerplate(entry.Memory))
			if memory == "" {
				continue
			}
			docs = append(docs, config.MemoryDoc{
				SessionID:  id,
				Seq:        entry.Seq,
				EntryIndex: e,
				HasEntry:   true,
				At:         entry.At,
				WorkDir:    entry.WorkDir,
				Privacy:    entryPrivacy(dir, id, entry.Privacy),
				Memory:     memory,
				Discarded:  entry.Discarded,
			})
		}
		return docs
	}
	af, exists, err := ReadMemory(dir, id)
	if err != nil || !exists {
		return nil
	}
	backfillMemoryIndex(dir, id, af, stamp)
	docs := make([]config.MemoryDoc, 0, len(af.Entries))
	for e, entry := range af.Entries {
		memory := strings.TrimSpace(stripMemoryBoilerplate(entry.Memory))
		if memory == "" {
			continue
		}
		docs = append(docs, config.MemoryDoc{
			SessionID:  id,
			Seq:        entry.Seq,
			EntryIndex: e,
			HasEntry:   true,
			At:         entry.At,
			WorkDir:    entry.WorkDir,
			Privacy:    entryPrivacy(dir, id, entry.Privacy),
			Memory:     memory,
			Discarded:  discardedExtract(entry.archivedMessages()),
		})
	}
	return docs
}

// sameMemoryStampsExcept compares two stamp sets ignoring one key,
// present on either side or neither.
func sameMemoryStampsExcept(a, b map[string]time.Time, ignore string) bool {
	for id, at := range a {
		if id == ignore {
			continue
		}
		if ob, ok := b[id]; !ok || !ob.Equal(at) {
			return false
		}
	}
	for id := range b {
		if id == ignore {
			continue
		}
		if _, ok := a[id]; !ok {
			return false
		}
	}
	return true
}

// memoryBoilerplatePrefixes are the compaction prompt's own instruction
// lines, which occasionally leak into a stored memory. Indexed as-is they
// pollute the term statistics with prompt text rather than content, so
// they are dropped before a memory enters the index.
var memoryBoilerplatePrefixes = []string{
	"record what you need to remember",
	"current task: write this memory",
	"reply with the memory and nothing else",
}

// StripRelatedMemory removes the <related-memory> blocks the harness injects
// into user turns. They are the harness quoting itself, not conversation: a
// memory that keeps them matches them again on the next query, so the same
// block is recalled, folded, and recalled forever. An unclosed block is cut
// to the end of the text, since everything after it came from the injection.
func StripRelatedMemory(text string) string {
	for _, pair := range [][2]string{
		{"<related-memory>", "</related-memory>"},
		{"<context-pack>", "</context-pack>"},
	} {
		open, close := pair[0], pair[1]
		for {
			start := strings.Index(text, open)
			if start < 0 {
				break
			}
			rest := text[start+len(open):]
			end := strings.Index(rest, close)
			if end < 0 {
				text = strings.TrimSpace(text[:start])
				break
			}
			text = text[:start] + " " + rest[end+len(close):]
		}
	}
	return text
}

// stripMemoryBoilerplate drops those prompt lines from a stored memory.
func stripMemoryBoilerplate(memory string) string {
	if memory == "" {
		return memory
	}
	lines := strings.Split(memory, "\n")
	kept := make([]string, 0, len(lines))
	dropped := false
	for _, line := range lines {
		low := strings.ToLower(strings.TrimSpace(line))
		match := false
		for _, prefix := range memoryBoilerplatePrefixes {
			if strings.HasPrefix(low, prefix) {
				match = true
				break
			}
		}
		if match {
			dropped = true
			continue
		}
		kept = append(kept, line)
	}
	if !dropped {
		return memory
	}
	return strings.Join(kept, "\n")
}

// The discarded extract's caps: a long single turn or value still
// contributes, but nothing dominates the field.
const (
	discardedTurnMax    = 240
	discardedValueMax   = 160
	discardedExtractMax = 16384
)

// discardedArgKeys are the tool arguments that name what was acted on.
var discardedArgKeys = map[string]bool{
	"command": true, "cmd": true, "dir": true, "file": true,
	"path": true, "pattern": true, "query": true, "url": true,
}

// discardedExtract condenses the chat a fold dropped away into the text the
// matcher indexes: the user's turns plus the nouns of what was done (tool
// names, commands, paths), stripped of assistant prose, tool chatter and
// harness notes. It is a recall aid at the lower field weight, not a
// transcript.
func discardedExtract(msgs []sessionstore.Message) string {
	var b strings.Builder
	add := func(text string, max int) {
		if b.Len() >= discardedExtractMax {
			return
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" {
			return
		}
		if runes := []rune(text); len(runes) > max {
			text = string(runes[:max])
		}
		room := discardedExtractMax - b.Len()
		if b.Len() > 0 {
			room--
		}
		if len(text) > room {
			text = strings.TrimSpace(text[:room])
			if text == "" {
				return
			}
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	for _, msg := range msgs {
		if b.Len() >= discardedExtractMax {
			break
		}
		switch {
		case msg.Role == llm.RoleUser:
			text := strings.TrimSpace(textutil.StripInjectedBlocks(msg.Content))
			if text == "" || strings.HasPrefix(text, "[system note]") {
				continue
			}
			add(text, discardedTurnMax)
		case msg.Role == llm.RoleAssistant:
			for _, call := range msg.ToolCalls {
				if b.Len() >= discardedExtractMax {
					break
				}
				add(call.Name, discardedValueMax)
				args := map[string]any{}
				if err := json.Unmarshal([]byte(call.Args), &args); err == nil {
					for key, raw := range args {
						if !discardedArgKeys[key] {
							continue
						}
						if text, ok := raw.(string); ok {
							add(text, discardedValueMax)
						}
					}
				}
			}
		case msg.Role == llm.RoleTool:
			add(msg.ToolName, discardedValueMax)
		}
	}
	return b.String()
}
