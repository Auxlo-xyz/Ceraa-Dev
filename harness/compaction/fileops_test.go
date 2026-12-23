package compaction

import (
	"fmt"
	"strings"
	"testing"

	"ceraa/harness/sessionstore"
)

func fileOp(tool, path, status string) sessionstore.Operation {
	return sessionstore.Operation{
		ID:     tool + ":" + path,
		Tool:   tool,
		Args:   map[string]any{"path": path},
		Status: sessionstore.OperationStatus(status),
	}
}

func TestRecordedFilesCountsCompletedFileToolsOnly(t *testing.T) {
	ops := []sessionstore.Operation{
		fileOp("read", "a.go", "completed"),
		fileOp("read", "a.go", "completed"),
		fileOp("edit_line", "a.go", "completed"),
		fileOp("write", "b.go", "completed"),
		fileOp("read", "d.go", "failed"),
		fileOp("bash", "e.go", "completed"),
		fileOp("question", "", "completed"),
	}
	paths, readSet, writeSet := RecordedFiles(ops)
	if len(paths) != 2 || paths[0] != "b.go" || paths[1] != "a.go" {
		t.Errorf("paths = %v, want [b.go a.go] deduped, newest first", paths)
	}
	if len(readSet) != 1 || !readSet["a.go"] {
		t.Errorf("readSet = %v, want only a.go", readSet)
	}
	if len(writeSet) != 2 || !writeSet["a.go"] || !writeSet["b.go"] {
		t.Errorf("writeSet = %v, want a.go and b.go", writeSet)
	}
}

// Shell calls name no path the log can trust, and a failed call touched
// nothing. Both stay out, or the recorded list starts asserting work that
// never happened.
func TestRecordedFilesExcludesShellAndFailures(t *testing.T) {
	ops := []sessionstore.Operation{
		{ID: "1", Tool: "bash", Args: map[string]any{"command": "rg foo"}, Status: sessionstore.StatusCompleted},
		fileOp("write", "b.go", "failed"),
	}
	paths, readSet, writeSet := RecordedFiles(ops)
	if len(paths) != 0 || len(readSet) != 0 || len(writeSet) != 0 {
		t.Errorf("paths = %v, want nothing recorded", paths)
	}
}

func TestAppendRecordedStaysInsideRelevantFiles(t *testing.T) {
	memory := fullMemory("- model recalled x.go")
	out := AppendRecorded(memory, []string{"a.go", "b.go"}, map[string]bool{"a.go": true}, map[string]bool{"a.go": true, "b.go": true})
	if !strings.Contains(out, "- model recalled x.go") {
		t.Error("the model-written recollection was disturbed")
	}
	recordedAt := strings.Index(out, "Files touched, from the record:")
	decisionsAt := strings.Index(out, "## Decisions")
	modelAt := strings.Index(out, "- model recalled x.go")
	if recordedAt < 0 || !(modelAt < recordedAt && recordedAt < decisionsAt) {
		t.Errorf("recorded block misplaced:\n%s", out)
	}
	if !strings.Contains(out, "- a.go (read, write)") || !strings.Contains(out, "- b.go (write)") {
		t.Errorf("markers wrong:\n%s", out)
	}
	// The appended lines sit inside a section body, so heading validation must
	// still pass afterwards.
	if err := validateMemory(out, ""); err != nil {
		t.Errorf("appended memory fails validation: %v", err)
	}
}

func TestAppendRecordedCapsAndElides(t *testing.T) {
	var reads []string
	for i := 0; i < MaxRecordedFiles+5; i++ {
		reads = append(reads, string(rune('a'+i%26))+string(rune('0'+i%10))+".go")
	}
	memory := fullMemory("None yet.")
	out := AppendRecorded(memory, reads, nil, nil)
	if !strings.Contains(out, "…and 5 more") {
		t.Errorf("no elision line:\n%s", out)
	}
	if err := validateMemory(out, ""); err != nil {
		t.Errorf("appended memory fails validation: %v", err)
	}
}

func TestAppendRecordedLeavesEmptyAndHeadinglessAlone(t *testing.T) {
	memory := fullMemory("- x.go")
	if out := AppendRecorded(memory, nil, nil, nil); out != memory {
		t.Error("empty sets changed the text")
	}
	other := "## Goal\nShip it.\n"
	if out := AppendRecorded(other, []string{"a.go"}, nil, nil); out != other {
		t.Error("missing heading changed the text rather than passing through")
	}
}

// fullMemory builds a memory carrying every required heading in order, with
// the given body under Files that matter, so validation-focused tests start from
// a text that passes before the append.
func fullMemory(relevantBody string) string {
	var b strings.Builder
	for _, heading := range requiredMemoryHeadings() {
		b.WriteString("## " + heading + "\n")
		if heading == "Relevant Files" {
			b.WriteString(relevantBody + "\n")
		} else {
			b.WriteString("Carried forward from the folded span for " + heading + " test grounding padding.\n")
		}
	}
	return b.String()
}

// A fold's Relevant Files grounding must not shrink to the last opKeep
// operations. When pruneRunHistory drops the oldest ones, their recorded
// paths merge into the session's persisted sets first, and
// SessionRecordedFiles still reports files the store no longer holds.
func TestRecordedFilesSurviveOperationPrune(t *testing.T) {
	sess := &sessionstore.Session{ID: "s"}
	// opKeep is 50; 55 completed reads, the first five of which name a file
	// only the dropped head will have.
	for i := 0; i < 55; i++ {
		path := "early.go"
		if i >= 5 {
			path = fmt.Sprintf("late%d.go", i)
		}
		sess.Operations = append(sess.Operations, fileOp("read", path, "completed"))
	}
	pruneRunHistory(sess)
	if len(sess.Operations) != 50 {
		t.Fatalf("operations = %d, want 50 after prune", len(sess.Operations))
	}
	paths, readSet, writeSet := SessionRecordedFiles(sess)
	if len(paths) == 0 {
		t.Fatal("no paths reported after the prune")
	}
	if paths[len(paths)-1] != "early.go" {
		t.Errorf("oldest reported path = %s, want early.go kept after the prune at the old end", paths[len(paths)-1])
	}
	if _, ok := readSet["early.go"]; !ok {
		t.Error("early.go missing from the read set")
	}
	if len(writeSet) != 0 {
		t.Errorf("writeSet = %v, want none", writeSet)
	}
	if len(sess.RecordedReads) == 0 {
		t.Error("the dropped operations' paths were not merged into the session's sets")
	}
}

// A recorded write from a pruned operation still counts as a write, not a
// read: the sets are separate, and pruning must not blur them.
func TestRecordedWritesSurviveOperationPrune(t *testing.T) {
	sess := &sessionstore.Session{ID: "s"}
	for i := 0; i < 55; i++ {
		path := "early-write.go"
		if i >= 5 {
			path = fmt.Sprintf("late%d.go", i)
		}
		sess.Operations = append(sess.Operations, fileOp("write", path, "completed"))
	}
	pruneRunHistory(sess)
	paths, readSet, writeSet := SessionRecordedFiles(sess)
	if len(paths) == 0 {
		t.Fatal("no paths reported after the prune")
	}
	if paths[len(paths)-1] != "early-write.go" {
		t.Errorf("oldest reported path = %s, want early-write.go kept after the prune at the old end", paths[len(paths)-1])
	}
	if _, ok := writeSet["early-write.go"]; !ok {
		t.Error("early-write.go missing from the write set")
	}
	if len(readSet) != 0 {
		t.Errorf("readSet = %v, want none", readSet)
	}
}

// The memory's cap keeps the newest end of the recorded list, not the
// alphabetically first: a file the session edited last must survive a cap
// that elides a file it read early and never touched again.
func TestRecordedFilesKeepTheNewestEnd(t *testing.T) {
	var ops []sessionstore.Operation
	ops = append(ops, fileOp("read", "aaa.go", "completed"))
	for i := 0; i < 22; i++ {
		ops = append(ops, fileOp("read", fmt.Sprintf("mid%02d.go", i), "completed"))
	}
	ops = append(ops, fileOp("write", "zzz.go", "completed"))
	paths, readSet, writeSet := RecordedFiles(ops)
	if len(paths) != 24 || paths[0] != "zzz.go" || paths[len(paths)-1] != "aaa.go" {
		t.Fatalf("paths = %v, want zzz.go newest and aaa.go oldest", paths)
	}
	if !writeSet["zzz.go"] || !readSet["aaa.go"] {
		t.Fatalf("sets wrong: %v %v", readSet, writeSet)
	}
	memory := fullMemory("None yet.")
	out := AppendRecorded(memory, paths, readSet, writeSet)
	if !strings.Contains(out, "- zzz.go (write)") {
		t.Error("the newest write fell out of the cap")
	}
	if strings.Contains(out, "- aaa.go") {
		t.Error("the oldest read survived the cap over a newer file")
	}
	if strings.Contains(out, "- mid00.go") {
		t.Error("an old read survived the cap over a newer file")
	}
	if err := validateMemory(out, ""); err != nil {
		t.Errorf("appended memory fails validation: %v", err)
	}
}

// A stored summary from before the rewording carries the legacy heading;
// the recorded list still lands inside that section.
func TestAppendRecordedReadsTheLegacyFilesHeading(t *testing.T) {
	memory := "## Objective\nShip it.\n## Relevant Files\n- model recalled x.go\n## Decisions\nFix in place.\n"
	out := AppendRecorded(memory, []string{"a.go"}, map[string]bool{"a.go": true}, nil)
	recordedAt := strings.Index(out, "Files touched, from the record:")
	decisionsAt := strings.Index(out, "## Decisions")
	if recordedAt < 0 || recordedAt > decisionsAt || !strings.Contains(out, "- a.go (read)") {
		t.Errorf("recorded block misplaced in a legacy summary:\n%s", out)
	}
}
