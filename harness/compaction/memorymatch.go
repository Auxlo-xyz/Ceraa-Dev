package compaction

import (
	"strings"
	"sync"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/sessiondb"
)

// The memory matcher's corpus loader. MatchMemories scores a query against
// every archived entry's summary across all sessions. The built index is
// cached per sessions dir and invalidated on the archive documents' mtimes,
// so a steady conversation pays only the query, sub-millisecond work, with
// a rebuild, tens of milliseconds over a few megabytes of summaries, only
// when an archive actually changed.

type memoryCacheEntry struct {
	stamps map[string]time.Time
	index  *config.MemoryIndex
}

var (
	memoryCacheMu sync.Mutex
	memoryCache   = map[string]memoryCacheEntry{}
)

// memoryStamps reads the archive documents' mtimes, the cheap invalidation
// signal. A document that fails to report reads as zero, so its first real
// write always looks like a change.
func memoryStamps(dir string) (map[string]time.Time, []string) {
	ids, err := sessiondb.DocList("archive", dir)
	if err != nil || len(ids) == 0 {
		return nil, nil
	}
	base := sessiondb.DocName("archive", dir)
	stamps := make(map[string]time.Time, len(ids))
	for _, id := range ids {
		mt, err := sessiondb.DocMtime(base + "/" + id)
		if err != nil {
			mt = time.Time{}
		}
		stamps[id] = mt
	}
	return stamps, ids
}

// MatchMemories scores the query against every archived summary. Nil when
// the session store keeps no archives (docs disabled, nothing compacted).
func MatchMemories(dir, query string) []config.MemoryMatch {
	stamps, ids := memoryStamps(dir)
	if stamps == nil {
		return nil
	}
	memoryCacheMu.Lock()
	cached, ok := memoryCache[dir]
	memoryCacheMu.Unlock()
	if ok && sameMemoryStamps(cached.stamps, stamps) {
		if cached.index == nil {
			return nil
		}
		return cached.index.Match(query)
	}

	// Rebuild outside the lock: two concurrent rebuilds are harmless, and
	// the readers behind them wait one extra query rather than each other.
	var docs []config.MemoryDoc
	for _, id := range ids {
		af, ok, err := ReadArchive(dir, id)
		if err != nil || !ok {
			continue
		}
		for _, entry := range af.Entries {
			if strings.TrimSpace(entry.Summary) == "" {
				continue
			}
			docs = append(docs, config.MemoryDoc{
				SessionID: id,
				Seq:       entry.Seq,
				At:        entry.At,
				Summary:   entry.Summary,
			})
		}
	}
	var index *config.MemoryIndex
	if len(docs) > 0 {
		index = config.BuildMemoryIndex(docs)
	}
	memoryCacheMu.Lock()
	memoryCache[dir] = memoryCacheEntry{stamps: stamps, index: index}
	memoryCacheMu.Unlock()
	if index == nil {
		return nil
	}
	return index.Match(query)
}

func sameMemoryStamps(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for id, at := range a {
		if ob, ok := b[id]; !ok || !ob.Equal(at) {
			return false
		}
	}
	return true
}
