package compaction

import (
	"fmt"
	"sort"
	"strings"

	"ceraa/harness/sessionstore"
)

// Recorded file operations, appended to the Relevant Files section of a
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
func RecordedFiles(ops []sessionstore.Operation) (reads, writes []string) {
	return sortRecorded(extractRecorded(ops))
}

// extractRecorded builds the read and write path sets from operations, the
// set-building half of RecordedFiles that pruneRunHistory and
// SessionRecordedFiles reuse.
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
		case "write", "edit_line", "batch_edit_file":
			writeSet[path] = true
		}
	}
	return readSet, writeSet
}

func sortRecorded(readSet, writeSet map[string]bool) (reads, writes []string) {
	for path := range readSet {
		reads = append(reads, path)
	}
	for path := range writeSet {
		writes = append(writes, path)
	}
	sort.Strings(reads)
	sort.Strings(writes)
	return reads, writes
}

// SessionRecordedFiles is RecordedFiles over the operations the session still
// holds, unioned with the paths pruneRunHistory merged into the session when
// it dropped older operations. The union keeps the memory's Relevant Files
// grounding cumulative over the whole session instead of silently shrinking
// to the last opKeep operations after every fold.
func SessionRecordedFiles(sess *sessionstore.Session) (reads, writes []string) {
	if sess == nil {
		return nil, nil
	}
	readSet, writeSet := extractRecorded(sess.Operations)
	for _, path := range sess.RecordedReads {
		if strings.TrimSpace(path) != "" {
			readSet[path] = true
		}
	}
	for _, path := range sess.RecordedWrites {
		if strings.TrimSpace(path) != "" {
			writeSet[path] = true
		}
	}
	return sortRecorded(readSet, writeSet)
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

// AppendRecorded adds the recorded file sets to the Relevant Files section of
// a validated memory. It runs after validation and before persistence, so
// every copy of the memory (checkpoint, archive, Learn) carries the same
// facts. Empty sets leave the text byte-identical.
func AppendRecorded(memory string, reads, writes []string) string {
	entries := mergeRecorded(reads, writes)
	if len(entries) == 0 {
		return memory
	}
	lines := strings.Split(memory, "\n")
	heading := indexOfMemoryHeading(lines, "Relevant Files", 0)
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
	recorded := make([]string, 0, len(entries)+1)
	recorded = append(recorded, "Recorded (tool log, not recollection):")
	shown := entries
	elided := 0
	if len(entries) > MaxRecordedFiles {
		shown = entries[:MaxRecordedFiles]
		elided = len(entries) - MaxRecordedFiles
	}
	recorded = append(recorded, shown...)
	if elided > 0 {
		recorded = append(recorded, fmt.Sprintf("…%d more recorded files elided", elided))
	}
	out := make([]string, 0, len(lines)+len(recorded))
	out = append(out, lines[:end]...)
	out = append(out, recorded...)
	out = append(out, lines[end:]...)
	return strings.Join(out, "\n")
}

func mergeRecorded(reads, writes []string) []string {
	writeSet := map[string]bool{}
	for _, path := range writes {
		writeSet[path] = true
	}
	seen := map[string]bool{}
	var entries []string
	for _, path := range reads {
		marker := "read"
		if writeSet[path] {
			marker = "read, write"
		}
		seen[path] = true
		entries = append(entries, fmt.Sprintf("- %s (%s)", path, marker))
	}
	for _, path := range writes {
		if seen[path] {
			continue
		}
		entries = append(entries, fmt.Sprintf("- %s (write)", path))
	}
	sort.Strings(entries)
	return entries
}
