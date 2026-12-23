package compaction

import (
	"fmt"
	"sort"
	"strings"

	"ceraa/harness/sessionstore"
)

// Recorded file operations, appended to the Files that matter section of a
// validated memory.
//
// The memory writer writes that section from memory ("list files touched"), and
// memory is exactly what a compaction just discarded. The operation log is the
// durable answer to the same question, so the fold appends it as recorded
// facts beneath the model's recollection. The heading stays model-written and
// untouched: this appends inside the section, never renames it, and a memory
// without the heading passes through unchanged.
//
// Only file tools with explicit paths are counted. Shell is deliberately
// excluded: a bash call's files are unparseable in principle (heredocs,
// redirections, computed paths), and a list that guesses is worse than one
// that admits its boundary. Reads count as reads, writes and edits as writes,
// LSP queries as reads. Only completed operations count: a failed call touched
// nothing.
//
// The sets are cumulative over the session, not scoped to the folded span. A
// span-scoped set would need operation timestamps the store does not keep, and
// a second answer derived differently from the same log is how two lists drift
// apart quietly. Cumulativity survives operation pruning the same way: when
// pruneRunHistory drops the oldest operations it first merges their paths into
// the session's persisted RecordedReads and RecordedWrites sets, and callers
// that must see the session's whole history read SessionRecordedFiles.
func RecordedFiles(ops []sessionstore.Operation) (paths []string, readSet, writeSet map[string]bool) {
	return recordedOrder(ops)
}

// recordedOrder walks the operations newest-first and returns the touched
// paths in first-seen order, so a path's position is the recency of the last
// operation that touched it, with the read and write sets that label each
// path. The order is what a memory's recorded-files cap keeps: entries[:cap]
// is the newest end, so the grounding never drops a file the session just
// edited in favor of one it touched early and never again. The read and write
// sets are the set-building half that pruneRunHistory reuses.
func recordedOrder(ops []sessionstore.Operation) (paths []string, readSet, writeSet map[string]bool) {
	readSet, writeSet = map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	for i := len(ops) - 1; i >= 0; i-- {
		op := ops[i]
		if op.Status != sessionstore.StatusCompleted {
			continue
		}
		path, _ := op.Args["path"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		touched := false
		switch op.Tool {
		case "read":
			readSet[path] = true
			touched = true
		case "write", "edit", "edit_line", "batch_edit_file":
			writeSet[path] = true
			touched = true
		}
		if touched && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths, readSet, writeSet
}

// extractRecorded builds the read and write path sets from operations, the
// set-building half that pruneRunHistory reuses.
func extractRecorded(ops []sessionstore.Operation) (readSet, writeSet map[string]bool) {
	readSet = map[string]bool{}
	writeSet = map[string]bool{}
	for _, op := range ops {
		if op.Status != sessionstore.StatusCompleted {
			continue
		}
		path, _ := op.Args["path"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		switch op.Tool {
		case "read":
			readSet[path] = true
		case "write", "edit", "edit_line", "batch_edit_file":
			writeSet[path] = true
		}
	}
	return readSet, writeSet
}

// SessionRecordedFiles is RecordedFiles over the operations the session still
// holds, with the paths pruneRunHistory merged into the session when it
// dropped older operations appended after them: those left the op log before
// every operation still standing, so they are the older end of the history.
// The union keeps the memory's Files that matter grounding cumulative over the
// whole session instead of silently shrinking to the last opKeep operations
// after every fold, and the newest end is what the memory's cap keeps.
func SessionRecordedFiles(sess *sessionstore.Session) (paths []string, readSet, writeSet map[string]bool) {
	if sess == nil {
		return nil, nil, nil
	}
	paths, readSet, writeSet = recordedOrder(sess.Operations)
	handled := map[string]bool{}
	for _, path := range paths {
		handled[path] = true
	}
	for _, set := range []struct {
		list []string
		into map[string]bool
	}{{sess.RecordedReads, readSet}, {sess.RecordedWrites, writeSet}} {
		for _, path := range set.list {
			if strings.TrimSpace(path) == "" || handled[path] {
				continue
			}
			handled[path] = true
			set.into[path] = true
			paths = append(paths, path)
		}
	}
	return paths, readSet, writeSet
}

// mergeRecordedInto unions the recorded paths of dropped operations into the
// session's persisted sets. The union is sorted and deduplicated, so pruning
// the same drop window twice writes the same bytes. Only paths the extract
// rules count enter the sets; everything else stays out, as always.
func mergeRecordedInto(sess *sessionstore.Session, dropped []sessionstore.Operation) {
	if sess == nil || len(dropped) == 0 {
		return
	}
	readSet, writeSet := extractRecorded(dropped)
	if len(readSet) == 0 && len(writeSet) == 0 {
		return
	}
	reads, writes := make([]string, 0, len(sess.RecordedReads)+len(readSet)), make([]string, 0, len(sess.RecordedWrites)+len(writeSet))
	seenReads, seenWrites := map[string]bool{}, map[string]bool{}
	for _, path := range append(append([]string(nil), sess.RecordedReads...), keysOf(readSet)...) {
		if !seenReads[path] {
			seenReads[path] = true
			reads = append(reads, path)
		}
	}
	for _, path := range append(append([]string(nil), sess.RecordedWrites...), keysOf(writeSet)...) {
		if !seenWrites[path] {
			seenWrites[path] = true
			writes = append(writes, path)
		}
	}
	sort.Strings(reads)
	sort.Strings(writes)
	sess.RecordedReads = reads
	sess.RecordedWrites = writes
}

func keysOf(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

// MaxRecordedFiles caps the appended list. Twenty lines of paths is grounding;
// two hundred is a second transcript riding inside the memory.
const MaxRecordedFiles = 20

// AppendRecorded adds the recorded file sets to the Files that matter
// section of a validated memory, or to the same section under its
// legacy heading in a stored summary. It runs after validation and
// before persistence, so every copy of the memory (checkpoint, memory,
// Learn) carries the same facts. Empty sets leave the text
// byte-identical.
func AppendRecorded(memory string, paths []string, readSet, writeSet map[string]bool) string {
	if len(paths) == 0 {
		return memory
	}
	lines := strings.Split(memory, "\n")
	heading := indexOfMemoryHeadingAny(lines, 0, "Files that matter")
	if heading < 0 {
		return memory
	}
	end := len(lines)
	for i := heading + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "## ") {
			end = i
			break
		}
	}
	recorded := make([]string, 0, len(paths)+2)
	recorded = append(recorded, "Files touched, from the record:")
	shown := paths
	elided := 0
	if len(paths) > MaxRecordedFiles {
		shown = paths[:MaxRecordedFiles]
		elided = len(paths) - MaxRecordedFiles
	}
	for _, path := range shown {
		switch {
		case readSet[path] && writeSet[path]:
			recorded = append(recorded, fmt.Sprintf("- %s (read, write)", path))
		case writeSet[path]:
			recorded = append(recorded, fmt.Sprintf("- %s (write)", path))
		default:
			recorded = append(recorded, fmt.Sprintf("- %s (read)", path))
		}
	}
	if elided > 0 {
		recorded = append(recorded, fmt.Sprintf("…and %d more", elided))
	}
	out := make([]string, 0, len(lines)+len(recorded))
	out = append(out, lines[:end]...)
	out = append(out, recorded...)
	out = append(out, lines[end:]...)
	return strings.Join(out, "\n")
}
