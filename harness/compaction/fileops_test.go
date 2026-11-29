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
	reads, writes := RecordedFiles(ops)
	if len(reads) != 1 || reads[0] != "a.go" {
		t.Errorf("reads = %v, want [a.go] deduped and sorted", reads)
	}
	if len(writes) != 2 || writes[0] != "a.go" || writes[1] != "b.go" {
		t.Errorf("writes = %v, want [a.go b.go]", writes)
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
	reads, writes := RecordedFiles(ops)
	if len(reads) != 0 || len(writes) != 0 {
		t.Errorf("reads = %v writes = %v, want both empty", reads, writes)
	}
}

func TestAppendRecordedStaysInsideRelevantFiles(t *testing.T) {
	memory := fullMemory("- model recalled x.go")
	out := AppendRecorded(memory, []string{"a.go"}, []string{"a.go", "b.go"})
	if !strings.Contains(out, "- model recalled x.go") {
		t.Error("the model-written recollection was disturbed")
	}
	recordedAt := strings.Index(out, "Recorded (tool log, not recollection):")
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
	out := AppendRecorded(memory, reads, nil)
	if !strings.Contains(out, "more recorded files elided") {
		t.Errorf("no elision line:\n%s", out)
	}
	if err := validateMemory(out, ""); err != nil {
		t.Errorf("appended memory fails validation: %v", err)
	}
}

func TestAppendRecordedLeavesEmptyAndHeadinglessAlone(t *testing.T) {
	memory := fullMemory("- x.go")
	if out := AppendRecorded(memory, nil, nil); out != memory {
		t.Error("empty sets changed the text")
	}
	other := "## Objective\nGoal.\n"
	if out := AppendRecorded(other, []string{"a.go"}, nil); out != other {
		t.Error("missing heading changed the text rather than passing through")
	}
}

// fullMemory builds a memory carrying every required heading in order, with
// the given body under Relevant Files, so validation-focused tests start from
// a text that passes before the append.
func fullMemory(relevantBody string) string {
	var b strings.Builder
	for _, heading := range requiredMemoryHeadings() {
		b.WriteString("## " + heading + "\n")
		if heading == "Relevant Files" {
			b.WriteString(relevantBody + "\n")
		} else {
			b.WriteString("Carried forward from the folded span for test grounding padding.\n")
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
	reads, writes := SessionRecordedFiles(sess)
	if len(reads) == 0 || reads[0] != "early.go" {
		t.Errorf("reads = %v, want early.go kept after the prune", reads)
	}
	if len(writes) != 0 {
		t.Errorf("writes = %v, want none", writes)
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
	reads, writes := SessionRecordedFiles(sess)
	if len(writes) == 0 || writes[0] != "early-write.go" {
		t.Errorf("writes = %v, want early-write.go kept after the prune", writes)
	}
	if len(reads) != 0 {
		t.Errorf("reads = %v, want none", reads)
	}
}
