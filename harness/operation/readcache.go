package operation

// Unchanged-file deduplication for the read tool.
//
// A session re-reads the same file far more often than the file changes, and
// every re-read pays a full read for content the model already has in context.
// This cache remembers, per session, which ranges of which files have been
// served and under what mtime and size. A read whose file still carries the
// same mtime and size, asking for a range already served, returns a one-line
// stub instead of the content again.
//
// The comparison is deliberately shallow: equal mtime and size is not a proof
// of identical content, but a write that changes content moves mtime, and the
// few ways to rewrite a file with an identical stat result leave the content
// identical too. On any mismatch the entry is replaced, so a changed file
// always reads in full.
//
// The stub is a statement about the file, not a substitute for it: it names
// the range and says the earlier content is still current, so a model that
// lost the earlier read can re-read a different range or use bash.
import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// readSeenWholeKey is the range key of a whole-file read.
const readSeenWholeKey = "all"

// readSeenMaxEntries caps how many files one session's cache remembers. When
// a session outgrows it the whole map is dropped rather than half-kept:
// losing dedup for a while is cheap, serving a stale stub would not be.
const readSeenMaxEntries = 2048

type readSeenEntry struct {
	modTime time.Time
	size    int64
	served  map[string]bool
}

// readSeenMaxSessions caps how many sessions the cache tracks at once. A
// long-lived daemon meets many state keys over its life; without a cap every
// one of them kept its full map forever. Sessions evict whole, oldest first,
// in the same spirit as the per-session cap: losing dedup for a while is
// cheap, serving a stale stub would not be.
const readSeenMaxSessions = 64

// readSeenCache remembers, per session, what has been read from each file.
type readSeenCache struct {
	mu      sync.Mutex
	entries map[string]map[string]*readSeenEntry // state key -> path -> entry
	order   []string                             // state keys in first-touch order
}

func newReadSeenCache() *readSeenCache {
	return &readSeenCache{entries: make(map[string]map[string]*readSeenEntry)}
}

// unchanged reports whether stateKey has already been served rangeKey of path
// and the file still carries the same mtime and size as when it was served.
func (c *readSeenCache) unchanged(stateKey, path string, info os.FileInfo, rangeKey string) bool {
	_, hit := c.stubFor(stateKey, path, info, rangeKey, readRange{}, false)
	return hit
}

// stubFor reports whether this read is already served and, when it is, the
// one-line stub to return.
//
// A whole-file read subsumes every later range of the same unchanged file: a
// model asking for lines 1-120 of a file it read whole still has those lines,
// and a real session paid a second full read for exactly that, reading lib.mjs
// whole in one run then re-reading 1-120 in the next. whole shapes the
// wording, because "your previous read of that range" would be false when the
// earlier read covered the whole file.
func (c *readSeenCache) stubFor(stateKey, path string, info os.FileInfo, rangeKey string, ranged readRange, hasRange bool) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[stateKey][path]
	if entry == nil || !entry.modTime.Equal(info.ModTime()) || entry.size != info.Size() {
		return "", false
	}
	whole := entry.served[readSeenWholeKey]
	if !whole && !entry.served[rangeKey] {
		return "", false
	}
	return readSeenStubText(path, ranged, hasRange, whole), true
}

// record notes that rangeKey of path was served, replacing any memory of an
// older version of the file.
func (c *readSeenCache) record(stateKey, path string, info os.FileInfo, rangeKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	byPath := c.entries[stateKey]
	if byPath == nil {
		if _, seen := c.entries[stateKey]; !seen && len(c.order) >= readSeenMaxSessions {
			delete(c.entries, c.order[0])
			c.order = c.order[1:]
		}
		byPath = make(map[string]*readSeenEntry)
		c.entries[stateKey] = byPath
		if _, seen := c.entries[stateKey]; seen {
			c.order = append(c.order, stateKey)
		}
	}
	entry := byPath[path]
	if entry == nil || !entry.modTime.Equal(info.ModTime()) || entry.size != info.Size() {
		if len(byPath) >= readSeenMaxEntries {
			byPath = make(map[string]*readSeenEntry)
			c.entries[stateKey] = byPath
		}
		entry = &readSeenEntry{modTime: info.ModTime(), size: info.Size(), served: make(map[string]bool)}
		byPath[path] = entry
	}
	entry.served[rangeKey] = true
}

// readSeenStubText is the one line a deduplicated read returns. wholeServed
// says the earlier read covered the whole file, which subsumes any range.
func readSeenStubText(path string, ranged readRange, hasRange, wholeServed bool) string {
	base := filepath.Base(path)
	if hasRange && !wholeServed {
		until := fmt.Sprintf("limit %d", ranged.Limit)
		if ranged.Limit == 0 {
			until = "to the end"
		}
		return fmt.Sprintf("unchanged: %s offset %d (%s) is identical to your previous read of that range (same mtime and size); no new content returned", base, ranged.Offset, until)
	}
	return fmt.Sprintf("unchanged: %s is identical to your previous full read (same mtime and size); no new content returned", base)
}

// seenReads returns the manager's dedup cache, creating it on first use.
//
// The one-time init guards on its own mutex rather than the manager's, so a
// lane goroutine can never wait on a lock a dispatch path may already hold.
var readSeenInit sync.Mutex

func (m *LocalManager) seenReads() *readSeenCache {
	readSeenInit.Lock()
	defer readSeenInit.Unlock()
	if m.readSeen == nil {
		m.readSeen = newReadSeenCache()
	}
	return m.readSeen
}
