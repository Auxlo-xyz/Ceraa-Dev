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
	if !strings.Contains(instruction, "Copy it word for word") ||
		!strings.Contains(instruction, "Do not change, drop, or argue with any line") {
		t.Fatal("locked instruction missing the plain copy framing")
	}
	if lockedHeading != "Goal Lock" {
		t.Fatalf("lockedHeading = %q, want the plain Goal Lock", lockedHeading)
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
	if unwired.lockedContext("s") != "" {
		t.Fatal("unwired compactor must lock nothing")
	}
	dir := t.TempDir()
	compactor := &Compactor{GoalDir: dir}
	if compactor.lockedContext("s") != "" {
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
	got := compactor.lockedContext("s")
	if !strings.Contains(got, "goal tool is the only writer") || !strings.Contains(got, "ssh push") {
		t.Fatalf("lock lost: %q", got)
	}
	paused := active
	paused.Status = goal.StatusPaused
	if _, err := store.Save(goal.GlobalKey, paused); err != nil {
		t.Fatal(err)
	}
	if compactor.lockedContext("s") != "" {
		t.Fatal("paused goal must not lock")
	}
}

// The lock is the one part of a checkpoint that may not be paraphrased: a
// memory that drops or rewrites a locked line fails validation and the fold
// retries, instead of quietly carrying mutated state forward.
func TestValidateMemoryRequiresEveryLockedLine(t *testing.T) {
	lock := "- Invariant: no shared mutable state across compaction boundaries\n- Decision: hmac, rejected jwt"
	memory := validTestMemory()
	headings := requiredMemoryHeadings()
	with := memory
	for i, heading := range headings {
		if heading == "Decisions" {
			next := headings[i+1]
			with = strings.Replace(memory, "## "+next,
				"## "+lockedHeading+"\n\n"+lock+"\n\n## "+next, 1)
			break
		}
	}
	if err := validateMemory(with, lock); err != nil {
		t.Fatalf("locked memory rejected: %v", err)
	}
	rewritten := strings.Replace(with, "hmac, rejected jwt", "hs256, rejected jwt", 1)
	if err := validateMemory(rewritten, lock); err == nil {
		t.Fatal("a rewritten locked line passed validation")
	}
	dropped := strings.Replace(with, "- Invariant: no shared mutable state across compaction boundaries\n", "", 1)
	if err := validateMemory(dropped, lock); err == nil {
		t.Fatal("a dropped locked line passed validation")
	}
}
