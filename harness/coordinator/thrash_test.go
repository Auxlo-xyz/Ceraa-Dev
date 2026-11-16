package coordinator

import (
	"strings"
	"testing"
)

func TestThrashNudgesOnRepeatedSignature(t *testing.T) {
	tr := newThrashTracker()
	if n := tr.observe("bash", "build failed\n more detail", ""); n != "" {
		t.Fatalf("first failure must not nudge: %s", n)
	}
	if n := tr.observe("bash", "build failed\n other", ""); n != "" {
		t.Fatalf("second failure must not nudge: %s", n)
	}
	n := tr.observe("bash", "build failed\n again", "")
	if !strings.Contains(n, "3 in a row") {
		t.Fatalf("third failure must nudge: %s", n)
	}
	// The same streak does not nudge twice.
	if n := tr.observe("bash", "build failed", ""); strings.Contains(n, "in a row") {
		t.Fatalf("re-nudge on the same streak: %s", n)
	}
	// A success resets the streak.
	if n := tr.observe("bash", "", ""); n != "" {
		t.Fatalf("success must not nudge: %s", n)
	}
	if n := tr.observe("bash", "build failed", ""); n != "" {
		t.Fatalf("streak should restart after success: %s", n)
	}
	// A different signature restarts the streak.
	tr.observe("bash", "build failed", "")
	tr.observe("bash", "build failed", "")
	if n := tr.observe("edit_file", "permission denied", ""); strings.Contains(n, "in a row") {
		t.Fatalf("a different signature must not carry the streak: %s", n)
	}
}

func TestThrashNudgesOnRepeatedFileEdits(t *testing.T) {
	tr := newThrashTracker()
	for i := 0; i < editRepeatLimit-1; i++ {
		if n := tr.observe("edit_file", "", "/tmp/main.go"); n != "" {
			t.Fatalf("edit %d must not nudge: %s", i+1, n)
		}
	}
	n := tr.observe("edit_file", "", "/tmp/main.go")
	if !strings.Contains(n, "/tmp/main.go") || !strings.Contains(n, "4 times") {
		t.Fatalf("the fourth edit must nudge: %s", n)
	}
	// Once per file.
	if n := tr.observe("edit_file", "", "/tmp/main.go"); n != "" {
		t.Fatalf("re-nudge on the same file: %s", n)
	}
	// Other files are unaffected.
	if n := tr.observe("edit_file", "", "/tmp/other.go"); n != "" {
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
