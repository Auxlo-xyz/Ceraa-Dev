package coordinator

import (
	"strings"
	"testing"
)

func TestThrashNudgesOnRepeatedSignature(t *testing.T) {
	tr := newThrashTracker()
	if n := tr.observe("bash", "build failed\n more detail", "", false); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	if n := tr.observe("bash", "build failed\n other", "", false); n != "" {
		t.Fatalf("second failure must not nudge: %s", n)
	}
	n := tr.observe("bash", "build failed\n again", "", false)
	if !strings.Contains(n, "3 in a row") {
		t.Fatalf("third failure must nudge: %s", n)
	}
	// The same streak does not nudge twice.
	if n := tr.observe("bash", "build failed", "", false); strings.Contains(n, "in a row") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
	// A success resets the streak.
	if n := tr.observe("bash", "", "", false); n != "" {
		t.Fatalf("success must not nudge: %s", n)
	}
	if n := tr.observe("bash", "build failed", "", false); n != "" {
		t.Fatalf("streak should restart after success: %s", n)
	}
	// A different signature restarts the streak.
	tr.observe("bash", "build failed", "", false)
	tr.observe("bash", "build failed", "", false)
	if n := tr.observe("edit_file", "permission denied", "", false); strings.Contains(n, "in a row") {
		t.Fatalf("a different signature must not carry the streak: %s", n)
	}
}

func TestThrashNudgesOnRepeatedFileEdits(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < editRepeatLimit-1; i++ {
		if n := tr.observe("edit_file", "", "/tmp/main.go", false); n != "" {
			t.Fatalf("edit %d must not nudge: %s", i+1, n)
		}
	}
	n := tr.observe("edit_file", "", "/tmp/main.go", false)
	if !strings.Contains(n, "/tmp/main.go") || !strings.Contains(n, "3 times") {
		t.Fatalf("the third edit must nudge: %s", n)
	}
	// Once per file.
	if n := tr.observe("edit_file", "", "/tmp/main.go", false); n != "" {
		t.Fatalf("re-nudge on the same file: %s", n)
	}
	// Other files are unaffected.
	if n := tr.observe("edit_file", "", "/tmp/other.go", false); n != "" {
		t.Fatalf("other file must not nudge: %s", n)
	}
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
	if n := tr.observe("bash", "build failed", "", true); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	n := tr.observe("bash", "build failed", "", true)
	if !strings.Contains(n, "large context") {
		t.Fatalf("second failure on an expensive turn must nudge: %s", n)
	}
	if n := tr.observe("bash", "build failed", "", true); strings.Contains(n, "in a row") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
}

func TestThrashCheapTurnKeepsThreeStreak(t *testing.T) {
	tr := newThrashTracker()
	tr.observe("bash", "build failed", "", false)
	if n := tr.observe("bash", "build failed", "", false); n != "" {
		t.Fatalf("cheap turn must not nudge at two: %s", n)
	}
}
