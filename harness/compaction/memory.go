package compaction

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/harness/redact"
	"ceraa/harness/sessionstore"
	"ceraa/internal/logger"
	"ceraa/internal/sessiondb"
	"ceraa/internal/sessiontombstone"
)

// Compaction deletes the messages it folds. That is the point: the head is
// replaced by a memory so the context fits. But it also means the only record of
// what was actually said and done is the memory's own account of itself.
//
// That is unfalsifiable. There is no way to ask "did the memory keep the part
// that mattered", because the thing it would be compared against no longer exists.
// Every judgement about memory quality is therefore an impression.
//
// The memory keeps the discarded messages, structured rather than pre-digest, so
// the question becomes answerable later without this having to guess which
// questions those will be. It is written unconditionally and read only when
// asked: the recall tool pulls an entry on demand, the way a fetch pulls a
// page, and nothing here is ever injected into a request unasked. A failure to
// write it must never fail the compaction.

// MemoryMaxBytes caps one entry, so a pathological session cannot fill the
// disk in a single write. Beyond this the head is dropped rather than
// truncated: a partial head that looks whole is worse than none. It says so
// when it happens, because the alternative is history that vanished quietly.
const MemoryMaxBytes = 4 << 20

// MemoryKind names which rewrite produced an entry.
const (
	// MemoryFold is a compaction: the discarded head is gone from the
	// transcript and this is the only copy.
	MemoryFold = "fold"
	// MemoryMerge is a tier merge: the messages did not change, but the
	// memories they produced were absorbed into one and are otherwise gone.
	MemoryMerge = "merge"
)

// MemoryStats is what the discarded turn cost, kept beside the messages it
// cost.
//
// A memory says what happened; this says what the happening cost. Without it a
// fold is only readable, not accountable: you cannot tell a compaction that
// saved money from one that spent 200k tokens to save them, which is the
// comparison that decides whether the threshold is set right.
type MemoryStats struct {
	// RunID and Step identify the turn this fold happened inside.
	RunID string `json:"run_id,omitempty"`
	Step  int    `json:"step,omitempty"`
	// Model and ProviderHost attribute the cost to a route rather than to a
	// model name alone.
	Model        string `json:"model,omitempty"`
	ProviderHost string `json:"provider_host,omitempty"`
	// Requests is how many provider calls the run had made.
	Requests int `json:"requests,omitempty"`
	// The four token counts are the cache story: input is what was re-sent,
	// cached_input is what the provider already had.
	InputTokens       int `json:"input_tokens,omitempty"`
	OutputTokens      int `json:"output_tokens,omitempty"`
	CachedInputTokens int `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens  int `json:"cache_write_tokens,omitempty"`
	// CostUSD is the run total at the moment of the fold. Known is false when
	// the provider's usage could not be trusted, and then this is not money.
	CostUSD   float64 `json:"cost_usd,omitempty"`
	CostKnown bool    `json:"cost_known,omitempty"`
	UsageNote string  `json:"usage_note,omitempty"`
	// MessagesBefore and MessagesAfter are the transcript this fold produced.
	MessagesBefore int `json:"messages_before,omitempty"`
	MessagesAfter  int `json:"messages_after,omitempty"`
}

// UnmarshalJSON accepts the legacy "summary" key beside "memory": memories
// stored before the rename (and any document the migration pass has not
// reached yet) still read. Writes always carry the new key.
func (e *MemoryEntry) UnmarshalJSON(data []byte) error {
	type plain MemoryEntry
	var raw struct {
		plain
		LegacySummary string `json:"summary"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*e = MemoryEntry(raw.plain)
	if e.Memory == "" {
		e.Memory = raw.LegacySummary
	}
	return nil
}

// MemoryEntry is one compaction's discarded head, plus the memory it produced.
type MemoryEntry struct {
	Kind    string    `json:"kind,omitempty"`
	Seq     int       `json:"seq"`
	At      time.Time `json:"at"`
	WorkDir string    `json:"work_dir,omitempty"`
	// Privacy is the privacy scope of the session the fold came from.
	// Empty is legacy: the session's stamp decides, else owner.
	Privacy   string                 `json:"privacy,omitempty"`
	Memory    string                 `json:"memory"`
	Discarded []sessionstore.Message `json:"discarded,omitempty"`
	// Absorbed is a merge's contribution: the memories a tier merge folded
	// into one. A fold leaves it empty because a fold discards messages rather
	// than memories.
	Absorbed  []string    `json:"absorbed,omitempty"`
	Truncated bool        `json:"truncated,omitempty"`
	Stats     MemoryStats `json:"stats,omitempty"`
}

// MemoryFile is the on-disk shape: the retained entries for one session.
type MemoryFile struct {
	SessionID string        `json:"session_id"`
	Entries   []MemoryEntry `json:"entries"`
}

// Persisted names. The memory* ones are the store; the legacy* ones are read
// during migration only and are never written by current code.
const (
	memoryDocNamespace         = "memory"
	memoryIndexNamespace       = "memory-index"
	legacyMemoryDocNamespace   = "archive"
	legacyMemoryIndexNamespace = "memidx"
	// The v2 marker re-runs the namespace pass once on stores the first
	// pass already marked: a store that diverged after that pass (new
	// folds landing in the legacy namespace while migrated entries sat
	// in the new one) only heals when the pass runs again and merges.
	memoryNamespaceMarker  = "memory-namespace-migrated-v2"
	memoryKeysMarker       = "memory-keys-migrated"
	legacyMemoryKeysMarker = "archive-migrated"
)

// memoryDocName is the faze document holding a session's memory.
func memoryDocName(dir, sessionID string) string {
	return sessiondb.DocName(memoryDocNamespace, dir) + "/" + sessionID
}

// legacyMemoryDocName is where the same document lived before the rename.
func legacyMemoryDocName(dir, sessionID string) string {
	return sessiondb.DocName(legacyMemoryDocNamespace, dir) + "/" + sessionID
}

// memoryPath is the sidecar for a session, beside the session file itself.
func memoryPath(dir, sessionID string) string {
	return filepath.Join(dir, sessionID+memorySuffix)
}

// legacyMemoryPath is the sidecar name before the rename.
func legacyMemoryPath(dir, sessionID string) string {
	return filepath.Join(dir, sessionID+legacyMemorySuffix)
}

// loadMemoryDoc reads a session's memory from both namespaces and merges
// them when both hold entries. Preferring the new namespace hid every fold
// written to the legacy one after the boot migration moved the old entries
// across: recall kept answering from the migrated half while newer folds
// sat unread in a fresh legacy document. A diverged store is one history
// split across two documents, so the read is the union, deduplicated and
// back in chronological order. Sidecars ride along as import sources for
// their own namespace, the way DocLoad already treats them.
func loadMemoryDoc(dir, sessionID string) ([]byte, bool, error) {
	raw, ok, _, err := loadMemoryDocState(dir, sessionID)
	return raw, ok, err
}

// loadMemoryDocState is loadMemoryDoc plus whether both namespaces held a
// document. Writers need that bit: a diverged store cannot take the fast
// append path, and its index has to be rebuilt from the merged history
// rather than appended to, because the index was written against whichever
// half the last fold could see.
func loadMemoryDocState(dir, sessionID string) (raw []byte, loaded, diverged bool, err error) {
	current, currentOK, currentErr := sessiondb.DocLoad(memoryDocName(dir, sessionID), memoryPath(dir, sessionID))
	legacy, legacyOK, legacyErr := sessiondb.DocLoad(legacyMemoryDocName(dir, sessionID), legacyMemoryPath(dir, sessionID))
	switch {
	case currentOK && legacyOK:
		merged, merr := mergeMemoryDocs(sessionID, current, legacy)
		if merr != nil {
			// One side unreadable: the readable half is still history
			// worth answering from, and hiding it behind the corrupt
			// half's error loses both.
			if _, cerr := decodeMemoryDoc(current); cerr == nil {
				return current, true, true, nil
			}
			if _, lerr := decodeMemoryDoc(legacy); lerr == nil {
				return legacy, true, true, nil
			}
			return nil, false, true, merr
		}
		return merged, true, true, nil
	case currentOK:
		return current, true, false, nil
	case legacyOK:
		return legacy, true, false, nil
	case currentErr != nil:
		return nil, false, false, currentErr
	default:
		return nil, false, false, legacyErr
	}
}

func decodeMemoryDoc(raw []byte) (MemoryFile, error) {
	var mf MemoryFile
	err := json.Unmarshal(raw, &mf)
	return mf, err
}

// mergeMemoryDocs unions two stored memory documents for one session.
func mergeMemoryDocs(sessionID string, docs ...[]byte) ([]byte, error) {
	merged := MemoryFile{SessionID: sessionID}
	for _, raw := range docs {
		mf, err := decodeMemoryDoc(raw)
		if err != nil {
			return nil, err
		}
		merged.Entries = append(merged.Entries, mf.Entries...)
	}
	merged.Entries = dedupMemoryEntries(merged.Entries)
	return json.Marshal(merged)
}

// dedupMemoryEntries drops exact repeats (the same entry present in both
// namespaces after a partial migration) and restores chronological order,
// which is the order entry numbers count in. Identity is the whole entry
// as marshaled: two folds that merely share a seq are distinct history
// and both stay.
func dedupMemoryEntries(entries []MemoryEntry) []MemoryEntry {
	seen := make(map[string]struct{}, len(entries))
	out := entries[:0]
	for _, entry := range entries {
		key, err := json.Marshal(entry)
		if err != nil {
			out = append(out, entry)
			continue
		}
		if _, dup := seen[string(key)]; dup {
			continue
		}
		seen[string(key)] = struct{}{}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Seq < out[j].Seq
	})
	return out
}

// memoryDocIDs lists a directory's memory session ids from the current
// namespace plus any the migration has not moved yet, deduplicated.
func memoryDocIDs(dir string) ([]string, error) {
	ids, err := sessiondb.DocList(memoryDocNamespace, dir)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		seen[id] = struct{}{}
	}
	if legacy, lerr := sessiondb.DocList(legacyMemoryDocNamespace, dir); lerr == nil {
		for _, id := range legacy {
			if _, ok := seen[id]; !ok {
				ids = append(ids, id)
			}
		}
	}
	// Subagent children fold under their own ids, but their archives are
	// working transcripts, not top-level memories: excluding them here
	// keeps them out of memory matching and recall listings. An explicit
	// recall by id still reads the child's index directly.
	top := ids[:0]
	for _, id := range ids {
		if !sessionstore.IsSubagentID(id) {
			top = append(top, id)
		}
	}
	return top, nil
}

// storeMemory appends an entry, retaining only the newest MemoryKeep.
//
// Best effort by design. The compaction has already succeeded by the time this is
// called, and losing the diagnostic is a smaller problem than failing the turn.
func (c *Compactor) storeMemory(sessionID string, entry MemoryEntry) {
	if c.MemoryDir == "" || sessionID == "" {
		return
	}
	if sessiontombstone.Is(sessiontombstone.Path(filepath.Join(c.MemoryDir, ".state")), sessionID) {
		return
	}
	entry = stripInjectedRecall(entry)
	// The retained summary is a plaintext copy of the fold's account:
	// scrub it and any absorbed memories here as well as at write time,
	// so an entry built by any other path is stored redacted too.
	entry.Memory = redact.SecretsInText(entry.Memory)
	for i := range entry.Absorbed {
		entry.Absorbed[i] = redact.SecretsInText(entry.Absorbed[i])
	}
	if len(entry.Discarded) == 0 && len(entry.Absorbed) == 0 && entry.Memory == "" {
		return
	}
	if entry.Kind == "" {
		entry.Kind = MemoryFold
	}
	if entry.At.IsZero() {
		entry.At = time.Now().UTC()
	}
	if entry.WorkDir == "" && c.WorkDir != "" {
		entry.WorkDir = c.WorkDir
	}
	// The epoch marker advances with the archive: a block suppressed before
	// this compaction is eligible again after it, since the messages that
	// carried it were folded away.
	RecordMemoryEpoch(c.MemoryDir, sessionID, entry.Seq)
	// Only redact a set that is actually there: redactMemoryMessages returns an
	// empty non-nil slice, which would rewrite an absent field as an empty list.
	if len(entry.Discarded) > 0 {
		entry.Discarded = redactMemoryMessages(entry.Discarded)
	}
	// Shrink before dropping. The head is not all-or-nothing: tool results
	// and the model's reasoning are the bulk of a large head and the least
	// worth keeping whole, while the user's own words - the directives the
	// memory exists to recover - ride to the end. Dropping the head whole
	// used to be the first move on an oversized entry, which erased every
	// raw user instruction in the span from recall in one stroke.
	entry.Discarded = shrinkMemoryMessages(entry.Discarded,
		memoryUserKeep, memoryAssistantKeep, memoryToolKeep)
	encoded, err := json.Marshal(entry)
	if err != nil {
		c.logf("memory: could not encode %s %d of session %s: %v", entry.Kind, entry.Seq, sessionID, err)
		return
	}
	if len(encoded) > MemoryMaxBytes {
		// Still over: shrink harder before anything is lost at all.
		entry.Discarded = shrinkMemoryMessages(entry.Discarded,
			memoryUserKeepTight, memoryAssistantKeepTight, memoryToolKeepTight)
		if encoded, err = json.Marshal(entry); err != nil {
			c.logf("memory: could not encode the shrunk %s %d of session %s: %v", entry.Kind, entry.Seq, sessionID, err)
			return
		}
	}
	if len(encoded) > MemoryMaxBytes {
		// The head goes rather than being cut in half. A partial head that looks
		// whole is worse than none, and this says so instead of leaving a hole
		// nobody will notice. Reaching here means even user text capped at
		// 4 KiB per message could not fit, which is a head of thousands of
		// messages rather than one worth a paragraph of directive.
		c.logf("memory: %s %d of session %s is %d bytes, over the %d cap even shrunk; the discarded head was NOT saved",
			entry.Kind, entry.Seq, sessionID, len(encoded), MemoryMaxBytes)
		entry.Truncated = true
		entry.Discarded = nil
		if encoded, err = json.Marshal(entry); err != nil {
			c.logf("memory: could not encode the trimmed %s %d of session %s: %v", entry.Kind, entry.Seq, sessionID, err)
			return
		}
	}

	// Writes land in the current namespace, the one reads prefer. This
	// used to write the legacy namespace while reads preferred the new
	// one, so after the boot migration moved the old entries across,
	// every new fold landed where recall never looked. The load merges
	// both namespaces, so a store that already diverged converges on
	// this write instead of splitting further.
	docName := memoryDocName(c.MemoryDir, sessionID)
	raw, loaded, diverged, lerr := loadMemoryDocState(c.MemoryDir, sessionID)
	idxName := memoryIndexDocName(c.MemoryDir, sessionID)
	var prevIdxRaw []byte
	canAppendIdx := false
	if existing, ok, gerr := sessiondb.DocGet(idxName); gerr == nil && ok && json.Valid(existing) {
		prevIdxRaw = existing
	}
	if lerr == nil && loaded && !diverged && prevIdxRaw != nil {
		// The index can take a fast append only when it is at least as
		// fresh as every document it summarises. A diverged store
		// rebuilds instead: its index was written against one half of
		// the history and appending would keep the other half missing
		// from matching.
		if idxAt, ierr := sessiondb.DocMtime(idxName); ierr == nil && !idxAt.Before(memoryDocMtime(c.MemoryDir, sessionID)) &&
			bytes.HasSuffix(bytes.TrimRight(prevIdxRaw, " \t\r\n"), []byte("]}")) &&
			!bytes.HasSuffix(bytes.TrimRight(prevIdxRaw, " \t\r\n"), []byte("[]}")) {
			canAppendIdx = true
		}
	}
	var out []byte
	if lerr == nil && loaded && json.Valid(raw) && bytes.HasSuffix(bytes.TrimRight(raw, " \t\r\n"), []byte("]}")) &&
		!bytes.HasSuffix(bytes.TrimRight(raw, " \t\r\n"), []byte("[]}")) {
		// Fast append. The stored memory is this marshaler's own output,
		// so the new entry slots in before the closing bracket and the
		// whole history is neither decoded nor re-encoded. Absent,
		// corrupt, or hand-edited memories fall through to the full
		// rewrite below.
		base := bytes.TrimRight(raw, " \t\r\n")
		out = make([]byte, 0, len(base)+len(encoded)+4)
		out = append(out, base[:len(base)-2]...) // drop the closing "]}"
		out = append(out, ',')
		out = append(out, encoded...)
		out = append(out, ']', '}')
	} else {
		memory := MemoryFile{SessionID: sessionID}
		// A corrupt or absent memory must not stop a new one being written.
		if lerr == nil && loaded {
			if err := json.Unmarshal(raw, &memory); err != nil {
				c.logf("memory: %s was unreadable and has been replaced: %v", sessionID, err)
				memory = MemoryFile{SessionID: sessionID}
			}
			memory.SessionID = sessionID
		}
		// No trimming. Every fold and every merge is kept, in order, for as long as
		// the session file exists. This used to keep only the newest MemoryKeep
		// entries, which meant the third fold in a session silently destroyed the
		// first one's only copy of the discarded messages.
		memory.Entries = append(memory.Entries, entry)
		var merr error
		out, merr = json.Marshal(memory)
		if merr != nil {
			c.logf("memory: could not encode the memory for session %s: %v", sessionID, merr)
			return
		}
	}
	// The faze document store is the only home: no JSON sidecar is written,
	// so there is no second copy to drift or leak. Best effort by design, the
	// fold having already succeeded, and a lost diagnostic says so instead of
	// leaving a hole nobody will notice.
	now := time.Now()
	if err := sessiondb.DocPutAt(docName, out, now); err != nil {
		c.logf("memory: could not store %s %d of session %s: %v", entry.Kind, entry.Seq, sessionID, err)
		return
	}
	// The merged history now lives under the current name, so the legacy
	// document has nothing left to add. Removing it converges a diverged
	// store; if the removal fails the merged read still deduplicates, so
	// this is best effort like the rest of the write.
	if lerr == nil && loaded {
		_ = sessiondb.DocDelete(legacyMemoryDocName(c.MemoryDir, sessionID))
	}
	c.updateMemoryIndex(sessionID, entry, out, now, lerr == nil && loaded, canAppendIdx, diverged, prevIdxRaw)
}

// memoryIndexEntry is the compact per-entry index stored under memidx in
// faze alongside the full memory: stripped memory prose, metadata, and the
// 16 KB discarded extract, with zero raw Discarded message slices so
// memory-match rebuilds and recall listing do not load megabytes of transcripts.
type memoryIndexEntry struct {
	Kind      string    `json:"kind,omitempty"`
	Seq       int       `json:"seq"`
	At        time.Time `json:"at"`
	WorkDir   string    `json:"work_dir,omitempty"`
	Privacy   string    `json:"privacy,omitempty"`
	Memory    string    `json:"memory"`
	Discarded string    `json:"discarded,omitempty"`
}

type memoryIndexFile struct {
	SessionID string             `json:"session_id"`
	Entries   []memoryIndexEntry `json:"entries"`
}

func memoryIndexDocName(dir, sessionID string) string {
	return sessiondb.DocName(memoryIndexNamespace, dir) + "/" + sessionID
}

func toMemoryIndexEntry(entry MemoryEntry) memoryIndexEntry {
	return memoryIndexEntry{
		Kind:      entry.Kind,
		Seq:       entry.Seq,
		At:        entry.At,
		WorkDir:   entry.WorkDir,
		Privacy:   entry.Privacy,
		Memory:    strings.TrimSpace(stripMemoryBoilerplate(stripScheduleSet(StripRelatedMemory(entry.Memory)))),
		Discarded: stripScheduleSet(StripRelatedMemory(discardedExtract(entry.Discarded))),
	}
}

// stripInjectedRecall removes harness-injected blocks from everything an
// entry keeps: related-memory blocks, because the memory is searched with
// the same lexical matcher and a stored block becomes a memory that
// matches itself, and schedule-set snapshots, because a job list frozen
// into the stored memory goes stale there and matching would keep
// surfacing jobs that no longer exist. The live checkpoint carries the
// fresh snapshot; the stored entry is history and keeps neither.
func stripInjectedRecall(entry MemoryEntry) MemoryEntry {
	entry.Memory = stripScheduleSet(StripRelatedMemory(entry.Memory))
	for i := range entry.Discarded {
		entry.Discarded[i].Content = stripScheduleSet(StripRelatedMemory(entry.Discarded[i].Content))
	}
	for i := range entry.Absorbed {
		entry.Absorbed[i] = stripScheduleSet(StripRelatedMemory(entry.Absorbed[i]))
	}
	return entry
}

func memoryFileToIndex(af MemoryFile) memoryIndexFile {
	entries := make([]memoryIndexEntry, len(af.Entries))
	for i, e := range af.Entries {
		entries[i] = toMemoryIndexEntry(e)
	}
	return memoryIndexFile{SessionID: af.SessionID, Entries: entries}
}

// memoryDocMtime is the newest write time across both namespaces, the
// freshness bar an index has to clear before it can be trusted to cover
// the whole history. Zero when neither document reports one.
func memoryDocMtime(dir, sessionID string) time.Time {
	var newest time.Time
	for _, name := range []string{memoryDocName(dir, sessionID), legacyMemoryDocName(dir, sessionID)} {
		if at, err := sessiondb.DocMtime(name); err == nil && at.After(newest) {
			newest = at
		}
	}
	return newest
}

// mergeMemoryIndexEntries unions index entries the way dedupMemoryEntries
// unions full ones: exact repeats drop, chronological order returns.
func mergeMemoryIndexEntries(lists ...[]memoryIndexEntry) []memoryIndexEntry {
	var all []memoryIndexEntry
	for _, list := range lists {
		all = append(all, list...)
	}
	seen := make(map[string]struct{}, len(all))
	out := all[:0]
	for _, entry := range all {
		key, err := json.Marshal(entry)
		if err != nil {
			out = append(out, entry)
			continue
		}
		if _, dup := seen[string(key)]; dup {
			continue
		}
		seen[string(key)] = struct{}{}
		out = append(out, entry)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Seq < out[j].Seq
	})
	return out
}

func (c *Compactor) updateMemoryIndex(sessionID string, entry MemoryEntry, memoryRaw []byte, at time.Time, hadPrev, canAppend, diverged bool, prevIdxRaw []byte) {
	idxName := memoryIndexDocName(c.MemoryDir, sessionID)
	idxEntry := toMemoryIndexEntry(entry)
	var idxOut []byte
	switch {
	case !hadPrev:
		raw, err := json.Marshal(memoryIndexFile{
			SessionID: sessionID,
			Entries:   []memoryIndexEntry{idxEntry},
		})
		if err != nil {
			return
		}
		idxOut = raw
	case canAppend:
		encEntry, err := json.Marshal(idxEntry)
		if err != nil {
			return
		}
		base := bytes.TrimRight(prevIdxRaw, " \t\r\n")
		idxOut = make([]byte, 0, len(base)+len(encEntry)+4)
		idxOut = append(idxOut, base[:len(base)-2]...)
		idxOut = append(idxOut, ',')
		idxOut = append(idxOut, encEntry...)
		idxOut = append(idxOut, ']', '}')
	default:
		var af MemoryFile
		if err := json.Unmarshal(memoryRaw, &af); err != nil {
			return
		}
		idx := memoryFileToIndex(af)
		if diverged && len(prevIdxRaw) > 0 {
			// The stored index summarised one half of a split history.
			// Union it with the rebuilt one so an entry only the index
			// still names stays matchable; exact repeats deduplicate.
			var prev memoryIndexFile
			if err := json.Unmarshal(prevIdxRaw, &prev); err == nil {
				idx.Entries = mergeMemoryIndexEntries(idx.Entries, prev.Entries)
			}
		}
		raw, err := json.Marshal(idx)
		if err != nil {
			return
		}
		idxOut = raw
	}
	_ = sessiondb.DocPutAt(idxName, idxOut, at)
}

// readMemoryIndex returns the compact index for sessionID when present and
// at least as fresh as both the memory document and any legacy sidecar.
func readMemoryIndex(dir, sessionID string) (memoryIndexFile, bool) {
	var idx memoryIndexFile
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return idx, false
	}
	idxName := memoryIndexDocName(dir, sessionID)
	raw, ok, err := sessiondb.DocGet(idxName)
	if err != nil || !ok {
		return idx, false
	}
	idxAt, ierr := sessiondb.DocMtime(idxName)
	// Fresh means at least as new as both namespaces' documents. Checking
	// only the legacy one let an index written against the post-migration
	// half pass as current while the migrated entries were missing from
	// matching.
	if docAt := memoryDocMtime(dir, sessionID); !docAt.IsZero() {
		if ierr != nil || idxAt.Before(docAt) {
			return idx, false
		}
	}
	for _, path := range []string{memoryPath(dir, sessionID), legacyMemoryPath(dir, sessionID)} {
		if fi, serr := os.Stat(path); serr == nil {
			if ierr != nil || fi.ModTime().After(idxAt) {
				return idx, false
			}
		}
	}
	if err := json.Unmarshal(raw, &idx); err != nil {
		return idx, false
	}
	return idx, true
}

func backfillMemoryIndex(dir, sessionID string, af MemoryFile, stamp time.Time) {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return
	}
	raw, err := json.Marshal(memoryFileToIndex(af))
	if err != nil {
		return
	}
	if stamp.IsZero() {
		if docAt := memoryDocMtime(dir, sessionID); !docAt.IsZero() {
			stamp = docAt
		} else {
			stamp = time.Now()
		}
	}
	_ = sessiondb.DocPutAt(memoryIndexDocName(dir, sessionID), raw, stamp)
}

// memoryStats reads what the turn being folded cost off the session's last run.
//
// The last run, not a search for "the current one". A fold can fire before the
// run has recorded any usage at all, and then the honest answer is a zero rather
// than the previous turn's numbers: an memory entry that misattributes cost to
// the wrong turn is worse than one that records none.
//
// CostKnown and UsageNote travel with the numbers because a total is not money
// unless the provider's counts described the requests, and a caller reading this
// months later has no other way to tell.
func memoryStats(sess *sessionstore.Session, before int) MemoryStats {
	stats := MemoryStats{MessagesBefore: before}
	if sess == nil || len(sess.Runs) == 0 {
		return stats
	}
	run := sess.Runs[len(sess.Runs)-1]
	stats.RunID = run.ID
	stats.Step = run.Step
	stats.Model = run.PricingModel
	stats.ProviderHost = run.ProviderHost
	stats.Requests = run.Requests
	stats.InputTokens = run.Usage.InputTokens
	stats.OutputTokens = run.Usage.OutputTokens
	stats.CachedInputTokens = run.Usage.CachedInputTokens
	stats.CacheWriteTokens = run.Usage.CacheWriteTokens
	stats.CostUSD = run.Cost.TotalUSD
	stats.CostKnown = run.Cost.Known
	stats.UsageNote = run.UsageTrust.Note
	return stats
}

// What one stored message keeps of each part when an entry must shrink.
// User text is what the memory is for - the directives and decisions spoken
// in the span - so it keeps the most; the model's own reasoning is dropped
// outright, because it is thinking, not record; tool results keep a short
// head, enough to know what ran and what it said in outline.
const (
	memoryUserKeep      = 12000
	memoryAssistantKeep = 4000
	memoryToolKeep      = 800
	// The tighter ladder, used only when the first pass still does not fit.
	memoryUserKeepTight      = 4000
	memoryAssistantKeepTight = 1200
	memoryToolKeepTight      = 300
)

// shrinkMemoryMessages caps the bulky parts of a discarded head, preserving
// user and assistant text at their keeps and dropping reasoning entirely.
// It copies, so the caller's slice is untouched.
func shrinkMemoryMessages(messages []sessionstore.Message, userKeep, assistantKeep, toolKeep int) []sessionstore.Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]sessionstore.Message, len(messages))
	for i, message := range messages {
		copied := message
		if len(copied.ToolResult) > toolKeep {
			copied.ToolResult = copied.ToolResult[:toolKeep] + "\n[tool result truncated for memory]"
		}
		if copied.Reasoning != "" {
			copied.Reasoning = ""
			copied.ReasoningDetails = nil
			copied.ReasoningNormalized = false
		}
		// Roles read as strings on purpose: the shrink ladder keys on what
		// the role is worth keeping, and llm's own vocabulary adds nothing
		// here but a second spelling of the same words.
		switch string(copied.Role) {
		case "user":
			if len(copied.Content) > userKeep {
				copied.Content = copied.Content[:userKeep] + "\n[user text truncated for memory]"
			}
		default:
			if len(copied.Content) > assistantKeep {
				copied.Content = copied.Content[:assistantKeep] + "\n[text truncated for memory]"
			}
		}
		out[i] = copied
	}
	return out
}

// redactMemoryMessages scrubs stored credential values out of the stored copy.
//
// The memory is a new plaintext file, so it should not become a place a secret
// outlives its store. What survives redaction is the part an audit needs: which
// tool ran, on which path, in what order, and what it said about the work. A
// redacted value is still a value you can see was there.
func redactMemoryMessages(messages []sessionstore.Message) []sessionstore.Message {
	out := make([]sessionstore.Message, 0, len(messages))
	for _, message := range messages {
		copied := message
		copied.Content = redact.SecretsInText(copied.Content)
		copied.ToolResult = redact.SecretsInText(copied.ToolResult)
		copied.Reasoning = redact.SecretsInText(copied.Reasoning)
		if len(copied.ToolCalls) > 0 {
			calls := make([]sessionstore.ToolCallRef, 0, len(copied.ToolCalls))
			for _, call := range copied.ToolCalls {
				call.Args = redactToolCallArgs(call.Args)
				calls = append(calls, call)
			}
			copied.ToolCalls = calls
		}
		if copied.ToolCall != nil {
			call := *copied.ToolCall
			call.Args = redactToolCallArgs(call.Args)
			copied.ToolCall = &call
		}
		out = append(out, copied)
	}
	return out
}

// secretRefKeys are argument keys whose value names a stored secret rather
// than carrying one: run_command_with_secret's schema defines "secret" as
// the name of the stored secret to inject and "env_var" as the environment
// variable to inject it as. The secret store resolves both at run time, so
// the memory keeps them whole: the name is what memory retrieval and an
// audit need to know which secret a call used, and masking it protects
// nothing. Top-level only, because the reference keys are schema fields.
var secretRefKeys = map[string]bool{"secret": true, "env_var": true}

// redactToolCallArgs scrubs one tool call's args without breaking their
// shape. Args decode as JSON; the reference keys are lifted out whole,
// everything else scrubs as structured data (redact.Secrets), and the
// result re-marshals so the stored copy stays parseable. Args that do
// not decode fall back to the text scrub, which masks only the credential
// span.
func redactToolCallArgs(raw string) string {
	var obj any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return redact.SecretsInText(raw)
	}
	var refs map[string]any
	if m, ok := obj.(map[string]any); ok {
		for key := range secretRefKeys {
			if v, exists := m[key]; exists {
				if refs == nil {
					refs = map[string]any{}
				}
				refs[key] = v
				delete(m, key)
			}
		}
	}
	scrubbed := redact.Secrets(obj)
	if refs != nil {
		if m, ok := scrubbed.(map[string]any); ok {
			for key, v := range refs {
				m[key] = v
			}
		}
	}
	out, err := json.Marshal(scrubbed)
	if err != nil {
		return redact.SecretsInText(raw)
	}
	return string(out)
}

// MigrateMemoryNamespaces moves documents stored under the pre-rename
// namespaces to their memory names. Each document is written under the new
// name before the old one is removed, so an interrupted pass loses nothing and
// a re-run converges. Returns how many documents it moved.
//
// When both namespaces hold a document for one session the store has
// diverged: folds kept landing in the legacy namespace after an earlier
// pass moved the old entries across. Overwriting either side would lose
// half the history, so the pass merges the entries instead, and rebuilds
// the session's index from the merged document, because the stored index
// was written against whichever half the last fold could see.
func MigrateMemoryNamespaces(memoryDir string) (int, error) {
	if memoryDir == "" {
		return 0, nil
	}
	moved := 0
	pairs := [][2]string{
		{legacyMemoryDocNamespace, memoryDocNamespace},
		{legacyMemoryIndexNamespace, memoryIndexNamespace},
	}
	for _, pair := range pairs {
		ids, err := sessiondb.DocList(pair[0], memoryDir)
		if err != nil {
			return moved, err
		}
		for _, id := range ids {
			oldName := sessiondb.DocName(pair[0], memoryDir) + "/" + id
			newName := sessiondb.DocName(pair[1], memoryDir) + "/" + id
			raw, ok, gerr := sessiondb.DocGet(oldName)
			if gerr != nil {
				return moved, gerr
			}
			if !ok {
				continue
			}
			out := raw
			diverged := false
			if existing, eok, eerr := sessiondb.DocGet(newName); eerr == nil && eok {
				merged, merr := mergeNamespaceDoc(pair[1], id, existing, raw)
				if merr == nil {
					out = merged
					diverged = true
				}
				// An unmergeable pair keeps the current document and
				// leaves the legacy one in place: the merged read
				// still answers from the readable half, and deleting
				// the other half would make the loss permanent.
				if merr != nil {
					continue
				}
			}
			if perr := sessiondb.DocPut(newName, out); perr != nil {
				return moved, perr
			}
			if derr := sessiondb.DocDelete(oldName); derr != nil {
				return moved, derr
			}
			moved++
			if diverged && pair[1] == memoryDocNamespace {
				if mf, derr := decodeMemoryDoc(out); derr == nil {
					backfillMemoryIndex(memoryDir, id, mf, time.Now())
				}
			}
		}
	}
	return moved, nil
}

// mergeNamespaceDoc unions the two halves of a diverged document, by the
// shape its namespace carries.
func mergeNamespaceDoc(namespace, sessionID string, docs ...[]byte) ([]byte, error) {
	if namespace == memoryIndexNamespace {
		merged := memoryIndexFile{SessionID: sessionID}
		for _, raw := range docs {
			var idx memoryIndexFile
			if err := json.Unmarshal(raw, &idx); err != nil {
				return nil, err
			}
			merged.Entries = append(merged.Entries, idx.Entries...)
		}
		merged.Entries = mergeMemoryIndexEntries(merged.Entries)
		return json.Marshal(merged)
	}
	return mergeMemoryDocs(sessionID, docs...)
}

// MigrateMemoryKeys rewrites stored memory documents that still carry
// the legacy "summary" JSON key, plus any sidecar files a store predating the
// faze document home still keeps beside the sessions. Byte-exact rewrites, no
// decode, so nothing a document carries can drop out of it. Best effort by
// design, and doubly safe: the decode side (MemoryEntry.UnmarshalJSON)
// accepts the old key forever, so a record this fails to rewrite loses
// nothing. Returns how many records it rewrote.
func MigrateMemoryKeys(memoryDir string) (int, error) {
	if memoryDir == "" {
		return 0, nil
	}
	n := 0
	names, err := sessiondb.DocList(memoryDocNamespace, memoryDir)
	if err == nil {
		base := sessiondb.DocName(memoryDocNamespace, memoryDir)
		for _, id := range names {
			raw, ok, gerr := sessiondb.DocGet(base + "/" + id)
			if gerr != nil || !ok {
				continue
			}
			out, changed := sessionstore.RenameSummaryKey(raw)
			if !changed {
				continue
			}
			if perr := sessiondb.DocPut(base+"/"+id, out); perr != nil {
				continue
			}
			n++
		}
	}
	// Legacy sidecars beside the sessions, when the store still keeps them.
	entries, rerr := os.ReadDir(memoryDir)
	if rerr != nil {
		return n, nil
	}
	for _, e := range entries {
		if e.IsDir() || !(strings.HasSuffix(e.Name(), memorySuffix) || strings.HasSuffix(e.Name(), legacyMemorySuffix)) {
			continue
		}
		path := filepath.Join(memoryDir, e.Name())
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			continue
		}
		out, changed := sessionstore.RenameSummaryKey(raw)
		if !changed {
			continue
		}
		if werr := os.WriteFile(path, out, 0o600); werr != nil {
			continue
		}
		n++
	}
	return n, nil
}

// MigrateMemoryKeysAtBoot runs the memory side of the key migration
// where the boot path wires the memory directory, logging what it moved and
// swallowing errors: the rewrite is best effort and the decode side accepts
// the old key regardless, so it must never hold a boot hostage.
//
// The pass reads every stored memory document, which is the whole memory
// on each boot, so once it completes it leaves a marker document and later
// boots skip it. New documents are written under the new key by current
// code; a downgraded binary that writes the old key again is covered by the
// decode side, and `ceraa memigrate` re-runs the full pass on demand.
func MigrateMemoryKeysAtBoot(memoryDir string) {
	if memoryDir == "" {
		return
	}
	migrateMemoryNamespacesAtBoot(memoryDir)
	marker := sessiondb.DocName(memoryKeysMarker, memoryDir)
	if _, ok, err := sessiondb.DocGet(marker); err == nil && ok {
		return
	}
	n, err := MigrateMemoryKeys(memoryDir)
	if err != nil {
		logger.Get().Warn("memory: memory-key migration failed: " + err.Error())
		return
	}
	if n > 0 {
		logger.Get().Info(fmt.Sprintf("memory: migrated %d stored memory(s) from the summary key to memory", n))
	}
	if perr := sessiondb.DocPut(marker, []byte("1")); perr != nil {
		logger.Get().Warn("memory: could not record the memory-key migration marker: " + perr.Error())
	}
}

// migrateMemoryNamespacesAtBoot runs the namespace rename once. A marker
// document keeps later boots from listing the legacy namespaces; the move is
// idempotent, so an interrupted pass simply runs again. The legacy key-marker
// is dropped so the key migration re-runs under its new name once.
func migrateMemoryNamespacesAtBoot(memoryDir string) {
	marker := sessiondb.DocName(memoryNamespaceMarker, memoryDir)
	if _, ok, err := sessiondb.DocGet(marker); err == nil && ok {
		return
	}
	moved, err := MigrateMemoryNamespaces(memoryDir)
	if err != nil {
		logger.Get().Warn("memory: namespace migration failed: " + err.Error())
		return
	}
	if moved > 0 {
		logger.Get().Info(fmt.Sprintf("memory: moved %d document(s) from the archive namespace", moved))
	}
	if perr := sessiondb.DocPut(marker, []byte("1")); perr != nil {
		logger.Get().Warn("memory: could not record the namespace migration marker: " + perr.Error())
	}
	_ = sessiondb.DocDelete(sessiondb.DocName(legacyMemoryKeysMarker, memoryDir))
}

// DeleteMemory removes every compaction-derived record for one session:
// the memory document and its legacy namespace, both index namespaces,
// the sidecar import sources, the epoch and legacy extraction
// watermark, and
// the usage-ledger keys naming the session. After it returns, recall
// and related-memory matching have nothing left to surface.
// legacyExtractWatermarkPath names the per-session cursor the removed
// cue-word extractor maintained. Nothing writes it any more; session
// deletion still removes it so old installs leave no orphan state.
func legacyExtractWatermarkPath(dir, sessionID string) string {
	hash := sha256.Sum256([]byte(sessionID))
	return filepath.Join(usageStateDir(dir), ".extract-watermark-"+hex.EncodeToString(hash[:8])+".json")
}

func DeleteMemory(dir, sessionID string) error {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	var firstErr error
	for _, name := range []string{
		memoryDocName(dir, sessionID),
		legacyMemoryDocName(dir, sessionID),
		memoryIndexDocName(dir, sessionID),
		sessiondb.DocName(legacyMemoryIndexNamespace, dir) + "/" + sessionID,
	} {
		if err := sessiondb.DocDelete(name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, path := range []string{
		memoryPath(dir, sessionID),
		legacyMemoryPath(dir, sessionID),
		memoryPath(dir, sessionID) + ".pre-faze",
		legacyMemoryPath(dir, sessionID) + ".pre-faze",
		epochPath(dir, sessionID),
		legacyExtractWatermarkPath(dir, sessionID),
	} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	usage := LoadUsage(dir)
	changed := false
	for key := range usage {
		if strings.HasPrefix(key, "open:"+sessionID+"/") || strings.HasPrefix(key, sessionID+"/") {
			delete(usage, key)
			changed = true
		}
	}
	if changed {
		SaveUsage(dir, usage)
	}
	// The seen set of every other session may name this session's
	// entries; scrub those keys, and drop this session's own seen file.
	seenFiles, _ := filepath.Glob(filepath.Join(dir, ".state", ".memory-seen-*.json"))
	hash := sha256.Sum256([]byte(sessionID))
	ownSeen := filepath.Join(dir, ".state", ".memory-seen-"+hex.EncodeToString(hash[:])+".json")
	for _, path := range seenFiles {
		if path == ownSeen {
			_ = os.Remove(path)
			continue
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			continue
		}
		var state struct {
			Epoch int            `json:"epoch"`
			Seen  map[string]int `json:"seen"`
		}
		if json.Unmarshal(raw, &state) != nil || state.Seen == nil {
			continue
		}
		dirty := false
		for key := range state.Seen {
			if strings.HasPrefix(key, sessionID+"/") {
				delete(state.Seen, key)
				dirty = true
			}
		}
		if dirty {
			if out, merr := json.Marshal(state); merr == nil {
				_ = os.WriteFile(path, out, 0o600)
			}
		}
	}
	_ = os.Remove(filepath.Join(dir, ".memory-seen-"+hex.EncodeToString(hash[:])+".json"))
	recallSuggestions.Lock()
	for owner, suggestion := range recallSuggestions.byOwner {
		if owner == sessionID || suggestion.session == sessionID {
			delete(recallSuggestions.byOwner, owner)
		}
	}
	recallSuggestions.Unlock()
	memoryCacheMu.Lock()
	delete(memoryCache, dir)
	memoryCacheMu.Unlock()
	return firstErr
}
