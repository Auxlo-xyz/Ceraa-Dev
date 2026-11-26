package compaction

import (
	"strings"
	"testing"

	"ceraa/harness/goal"
)

func TestLockedInstructionCarriesTheLockVerbatim(t *testing.T) {
	lock := "- Invariant: no shared mutable state across compaction boundaries"
	instruction := compactionInstruction(1, nil, lock)
	if !strings.Contains(instruction, lockedHeading) {
		t.Fatal("locked instruction missing the locked heading")
	}
	if !strings.Contains(instruction, lock) {
		t.Fatal("locked instruction missing the lock verbatim")
	}
	if !strings.Contains(instruction, "never re-litigate") {
		t.Fatal("locked instruction missing the settled framing")
	}
	plain := compactionInstruction(1, nil, "")
	if strings.Contains(plain, lockedHeading) {
		t.Fatal("plain instruction must not carry the locked heading")
	}
}

func TestValidateMemoryRequiresTheLockedHeadingWhenLocked(t *testing.T) {
	memory := validTestMemory()
	if err := validateMemory(memory, ""); err != nil {
		t.Fatalf("plain memory rejected without a lock: %v", err)
	}
	if err := validateMemory(memory, "- Decision: x"); err == nil {
		t.Fatal("locked compaction accepted a memory without the locked heading")
	}
	// Insert the locked heading right after Decisions, where the instruction
	// tells the model to put it.
	headings := requiredMemoryHeadings()
	with := memory
	for i, heading := range headings {
		if heading == "Decisions" {
			next := headings[i+1]
			with = strings.Replace(memory, "## "+next, "## "+lockedHeading+"\n\n- Decision: x, rejected y\n\n## "+next, 1)
			break
		}
	}
	if err := validateMemory(with, "- Decision: x, rejected y"); err != nil {
		t.Fatalf("locked memory rejected: %v", err)
	}
}

func TestLockedContextReadsTheActiveGoal(t *testing.T) {
	unwired := &Compactor{}
	if unwired.lockedContext() != "" {
		t.Fatal("unwired compactor must lock nothing")
	}
	dir := t.TempDir()
	compactor := &Compactor{GoalDir: dir}
	if compactor.lockedContext() != "" {
		t.Fatal("no goal yet")
	}
	store, err := goal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	active := goal.Goal{
		Objective:  "ship the fold",
		Status:     goal.StatusActive,
		Invariants: []string{"goal tool is the only writer"},
		Decisions:  []goal.Decision{{Choice: "ssh push", Rejected: "https token", Why: "rotation"}},
	}
	if _, err := store.Save(goal.GlobalKey, active); err != nil {
		t.Fatal(err)
	}
	got := compactor.lockedContext()
	if !strings.Contains(got, "goal tool is the only writer") || !strings.Contains(got, "ssh push") {
		t.Fatalf("lock lost: %q", got)
	}
	paused := active
	paused.Status = goal.StatusPaused
	if _, err := store.Save(goal.GlobalKey, paused); err != nil {
		t.Fatal(err)
	}
	if compactor.lockedContext() != "" {
		t.Fatal("paused goal must not lock")
	}
}
