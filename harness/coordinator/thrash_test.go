package coordinator

import (
	"strings"
	"testing"
)

func TestThrashNudgesOnRepeatedSignature(t *testing.T) {
	tr := newThrashTracker()
	if n, _ := tr.observe("bash", "build failed\n more detail", nil, false); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "build failed\n other", nil, false); n != "" {
		t.Fatalf("second failure must not nudge: %s", n)
	}
	n, tripped := tr.observe("bash", "build failed\n again", nil, false)
	if !strings.Contains(n, "3 in a row") || !tripped {
		t.Fatalf("third failure must nudge and trip rollback: %s tripped=%v", n, tripped)
	}
	// The same streak does not nudge twice.
	if n, _ := tr.observe("bash", "build failed", nil, false); strings.Contains(n, "in a row") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
	// A success resets the streak.
	if n, _ := tr.observe("bash", "", nil, false); n != "" {
		t.Fatalf("success must not nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "build failed", nil, false); n != "" {
		t.Fatalf("streak should restart after success: %s", n)
	}
	// A different signature restarts the streak.
	tr.observe("bash", "build failed", nil, false)
	tr.observe("bash", "build failed", nil, false)
	if n, _ := tr.observe("edit_file", "permission denied", nil, false); strings.Contains(n, "in a row") {
		t.Fatalf("a different signature must not carry the streak: %s", n)
	}
}

func TestThrashNudgesOnRepeatedFileEdits(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < editRepeatNudgeLimit-1; i++ {
		if n, _ := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false); n != "" {
			t.Fatalf("edit %d must not nudge: %s", i+1, n)
		}
	}
	n, tripped := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false)
	if !strings.Contains(n, "/tmp/main.go") || !strings.Contains(n, "3 times") || tripped {
		t.Fatalf("the third distinct successful edit must nudge only, no rollback: %s tripped=%v", n, tripped)
	}
	// Edits four and five stay quiet and still do not roll back.
	for i := editRepeatNudgeLimit + 1; i < editRepeatRollbackLimit; i++ {
		if n, tripped := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false); n != "" || tripped {
			t.Fatalf("edit %d must not re-nudge or roll back: %s tripped=%v", i, n, tripped)
		}
	}
	// The sixth unverified edit trips rollback exactly once.
	n, tripped = tr.observe("edit_file", "", []string{"/tmp/main.go"}, false)
	if !strings.Contains(n, "6 times") || !tripped {
		t.Fatalf("the sixth unverified edit must trip rollback: %s tripped=%v", n, tripped)
	}
	if n, tripped := tr.observe("edit_file", "", []string{"/tmp/main.go"}, false); n != "" || tripped {
		t.Fatalf("rollback must not re-trip on the same file: %s tripped=%v", n, tripped)
	}
	// Other files are unaffected.
	if n, _ := tr.observe("edit_file", "", []string{"/tmp/other.go"}, false); n != "" {
		t.Fatalf("other file must not nudge: %s", n)
	}
}

// A multi-file batch counts each path it touched, so one call that edits three
// files is three files of churn, not one invisible operation.
func TestThrashCountsEveryPathOfABatch(t *testing.T) {
	tr := newThrashTracker()
	paths := []string{"/tmp/a.go", "/tmp/b.go"}
	for i := 0; i < editRepeatNudgeLimit-1; i++ {
		if n, _ := tr.observe("batch_edit_file", "", paths, false); n != "" {
			t.Fatalf("batch %d must not nudge: %s", i+1, n)
		}
	}
	n, tripped := tr.observe("batch_edit_file", "", paths, false)
	if !strings.Contains(n, "/tmp/a.go") || !strings.Contains(n, "/tmp/b.go") || tripped {
		t.Fatalf("the nudge must name every path over the limit without rollback: %s tripped=%v", n, tripped)
	}
}

// A passing check is what the edit-repeat nudge asks for between edits, so a
// bash success clears the count and a fresh round of edits can nudge again.
func TestThrashBashSuccessClearsEditGrind(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < editRepeatNudgeLimit; i++ {
		if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); i < editRepeatNudgeLimit-1 && n != "" {
			t.Fatalf("edit %d must not nudge yet: %s", i+1, n)
		}
	}
	if n, _ := tr.observe("bash", "", nil, false); n != "" {
		t.Fatalf("the passing check itself must not nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); n != "" {
		t.Fatalf("a post-check edit starts fresh, got: %s", n)
	}
	if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); n != "" {
		t.Fatalf("still under the limit after the reset, got: %s", n)
	}
	if n, _ := tr.observe("bash", "exit status 1\nboom", []string{"core.go"}, false); !strings.Contains(n, "without a passing check") {
		t.Fatalf("third post-check edit must nudge again: %s", n)
	}
}

// An unrelated non-zero exit must not read as the same grinding failure: the
// bare error of both is "exit status 1". The command distinguishes them, so
// the signature the runner hands observe differs and the streak stays honest.
func TestThrashBashCommandsDoNotCollide(t *testing.T) {
	rgErr := "rg no-matches\nexit status 1"
	compilerErr := "go build ./...\nexit status 1: cannot find package"
	if n := trObserveCmd("rg no-matches", rgErr, false); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	if n := trObserveCmd("go build ./...", compilerErr, false); n != "" {
		t.Fatalf("a different command is a different attempt, got: %s", n)
	}
}

// trObserveCmd feeds observe the way the runner does: command first line, then
// the bare error.
func trObserveCmd(cmd, errText string, expensive bool) string {
	tr := newThrashTracker()
	note, _ := tr.observe("bash", cmd+"\n"+errText, nil, expensive)
	return note
}

func TestSigForNormalisesNoise(t *testing.T) {
	a := sigFor("bash", "go build: exit 1\n\tmain.go:42: error")
	b := sigFor("bash", "go build: exit 1\n\tmain.go:43: error")
	if a != b {
		t.Fatalf("the first line is the signature, not the detail:\n%s\n%s", a, b)
	}
	if sigFor("bash", "  spaced\t\terr  ") != "bash: spaced err" {
		t.Fatalf("whitespace not collapsed: %q", sigFor("bash", "  spaced\t\terr  "))
	}
}

func TestThrashNudgesEarlierOnExpensiveTurns(t *testing.T) {
	tr := newThrashTracker()
	if n, _ := tr.observe("bash", "build failed", nil, true); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	n, _ := tr.observe("bash", "build failed", nil, true)
	if !strings.Contains(n, "large context") {
		t.Fatalf("second failure on an expensive turn must nudge: %s", n)
	}
	if n, _ := tr.observe("bash", "build failed", nil, true); strings.Contains(n, "in a row") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
}

func TestThrashCheapTurnKeepsThreeStreak(t *testing.T) {
	tr := newThrashTracker()
	tr.observe("bash", "build failed", nil, false)
	if n, _ := tr.observe("bash", "build failed", nil, false); n != "" {
		t.Fatalf("cheap turn must not nudge at two: %s", n)
	}
}
