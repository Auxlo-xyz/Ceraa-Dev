package compaction

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/memeval"
)

// The related-memory usage ledger and the compaction epoch.
//
// Two facts outlive one block and shape the next one. First, whether an entry
// the block showed was ever opened: a key injected again and again with no
// open is cost without return, and the ranking should stop paying for it.
// Second, how many compactions the session has had: a block shown before a
// compaction was folded away with the messages around it, so suppressing the
// same entry forever would hide it from the only context that still remembers
// it. The epoch is what makes the suppression last exactly one compaction
// span instead of one session - and a session can run for days.
//
// Both are best effort. Losing either file costs one repeated block or one
// stale demotion, never a failed turn.

// usageStateDir is the sidecar directory beside the session store, shared
// with the seen set.
func usageStateDir(dir string) string { return filepath.Join(dir, ".state") }

func usagePath(dir string) string { return filepath.Join(usageStateDir(dir), ".memory-usage.json") }

func epochPath(dir, sessionID string) string {
	hash := sha256.Sum256([]byte(sessionID))
	return filepath.Join(usageStateDir(dir), ".memory-epoch-"+hex.EncodeToString(hash[:8]))
}

// usageCache is the parsed ledger per path under its mtime and size
// stamp. The ledger is read per message for ranking and re-read by
// every record call; the file only moves when a block shows or an
// entry opens. Callers mutate the returned map, so loads hand out a
// copy and the cache keeps its own.
type usageCacheEntry struct {
	modTime time.Time
	size    int64
	raw     []byte
	usage   map[string]memeval.Usage
}

var (
	usageCacheMu sync.Mutex
	usageCache   = map[string]usageCacheEntry{}
)

func cloneUsage(usage map[string]memeval.Usage) map[string]memeval.Usage {
	out := make(map[string]memeval.Usage, len(usage))
	for k, v := range usage {
		out[k] = v
	}
	return out
}

// LoadUsage reads the ledger for a store directory. A missing or unreadable
// ledger is an empty one: every key is unjudged.
func LoadUsage(dir string) map[string]memeval.Usage {
	if dir == "" {
		return map[string]memeval.Usage{}
	}
	path := usagePath(dir)
	if info, err := os.Stat(path); err == nil {
		usageCacheMu.Lock()
		entry, ok := usageCache[path]
		usageCacheMu.Unlock()
		if ok && entry.size == info.Size() && entry.modTime.Equal(info.ModTime()) {
			return cloneUsage(entry.usage)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return map[string]memeval.Usage{}
		}
		usage, err := memeval.ParseUsage(data)
		if err != nil {
			return map[string]memeval.Usage{}
		}
		usageCacheMu.Lock()
		if len(usageCache) > 8 {
			usageCache = map[string]usageCacheEntry{}
		}
		usageCache[path] = usageCacheEntry{modTime: info.ModTime(), size: info.Size(), raw: data, usage: cloneUsage(usage)}
		usageCacheMu.Unlock()
		return usage
	}
	return map[string]memeval.Usage{}
}

// SaveUsage writes the ledger through a temp file and a rename, so a
// concurrent reader sees the old file or the new one, never a torn one.
// Callers re-read before saving when they hold no lock; last writer wins,
// which for a ranking hint is acceptable.
func SaveUsage(dir string, usage map[string]memeval.Usage) {
	if dir == "" {
		return
	}
	data, err := json.Marshal(memeval.UsageLedger{Entries: usage})
	if err != nil {
		return
	}
	path := usagePath(dir)
	// Persist only on change: a record call that lands on the same
	// ledger bytes (a duplicate open, a re-shown key at the same
	// turn) must not rewrite the file.
	usageCacheMu.Lock()
	entry, cached := usageCache[path]
	usageCacheMu.Unlock()
	if cached && bytes.Equal(entry.raw, data) {
		return
	}
	if err := os.MkdirAll(usageStateDir(dir), 0o700); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		return
	}
	if info, err := os.Stat(path); err == nil {
		usageCacheMu.Lock()
		usageCache[path] = usageCacheEntry{modTime: info.ModTime(), size: info.Size(), raw: data, usage: cloneUsage(usage)}
		usageCacheMu.Unlock()
	}
}

// RecordMemoryInjected counts the keys a block just showed. The ledger is
// re-read first so a concurrent writer's counts are not dropped.
func RecordMemoryInjected(dir string, keys []string, turn int) {
	if dir == "" || len(keys) == 0 {
		return
	}
	usage := LoadUsage(dir)
	for _, key := range keys {
		u := usage[key]
		u.Injected++
		u.Last = turn
		usage[key] = u
	}
	SaveUsage(dir, usage)
}

// RecordMemoryOpened marks that recall opened an entry. The key is the entry's
// own, not the injected one: an open is evidence about (session, entry)
// however many seq numbers the block may have shown it under.
func RecordMemoryOpened(dir, session string, entry int) {
	if dir == "" || session == "" {
		return
	}
	usage := LoadUsage(dir)
	key := OpenKey(session, entry)
	u := usage[key]
	u.Opened++
	usage[key] = u
	SaveUsage(dir, usage)
}

// RecordNoteOpened marks that a note file was read.
func RecordNoteOpened(dir, path string) {
	if dir == "" || path == "" {
		return
	}
	usage := LoadUsage(dir)
	key := NoteKey(path)
	u := usage[key]
	u.Opened++
	usage[key] = u
	SaveUsage(dir, usage)
}

// OpenKey names an opened memory entry independently of the seq number the
// block showed it under.
func OpenKey(session string, entry int) string {
	return "open:" + session + "/" + strconv.Itoa(entry)
}

// NoteKey names a note in the ledger.
func NoteKey(path string) string { return "note:" + path }

// MemoryEpoch is the session's compaction generation: the seq of the last
// memory entry written, 0 before the first compaction. A block's suppression
// state lasts one epoch.
func MemoryEpoch(dir, sessionID string) int {
	if dir == "" || sessionID == "" {
		return 0
	}
	data, err := os.ReadFile(epochPath(dir, sessionID))
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return n
}

// RecordMemoryEpoch advances the session's compaction generation. Called by
// storeMemory, so the marker always agrees with the archive it describes.
func RecordMemoryEpoch(dir, sessionID string, seq int) {
	if dir == "" || sessionID == "" || seq <= 0 {
		return
	}
	if err := os.MkdirAll(usageStateDir(dir), 0o700); err != nil {
		return
	}
	tmp := epochPath(dir, sessionID) + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(seq)), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, epochPath(dir, sessionID))
}
