package operation

import (
	"strings"
	"testing"
)

func TestShellFailureViewLeadsWithExitCode(t *testing.T) {
	out := shellFailureView("exit status 2", "line one\n...[output truncated]...\nerror: aborting")
	if !strings.HasPrefix(out, "exit code 2") {
		t.Fatalf("exit code must lead the view: %q", out)
	}
	if !strings.Contains(out, "error: aborting") {
		t.Fatalf("tail must survive: %q", out)
	}
}

func TestShellFailureViewWithoutExitCode(t *testing.T) {
	out := shellFailureView("context deadline exceeded", "partial output")
	if !strings.HasPrefix(out, "command failed:") {
		t.Fatalf("unclassified failure keeps its text: %q", out)
	}
}
