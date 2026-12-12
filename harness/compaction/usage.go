package compaction

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

// LoadUsage reads the ledger for a store directory. A missing or unreadable
// ledger is an empty one: every key is unjudged.
func LoadUsage(dir string) map[string]memeval.Usage {
	if dir == "" {
		return map[string]memeval.Usage{}
	}
	data, err := os.ReadFile(usagePath(dir))
	if err != nil {
		return map[string]memeval.Usage{}
	}
	usage, err := memeval.ParseUsage(data)
	if err != nil {
		return map[string]memeval.Usage{}
	}
	return usage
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
	if err := os.MkdirAll(usageStateDir(dir), 0o755); err != nil {
		return
	}
	tmp := usagePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, usagePath(dir))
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
	if err := os.MkdirAll(usageStateDir(dir), 0o755); err != nil {
		return
	}
	tmp := epochPath(dir, sessionID) + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(seq)), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, epochPath(dir, sessionID))
}
