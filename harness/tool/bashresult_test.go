package tool

import (
	"strings"
	"testing"

	"ceraa/harness/operation"
)

// The failed shell view already leads with the exit code and carries the
// captured output. Appending Error repeated the same status line, so the
// result is the view alone.
func TestBashResultDoesNotRepeatTheFailureStatus(t *testing.T) {
	var b BashTool
	got := b.TranslateResult(operation.Operation{
		Status: operation.StatusFailed,
		Output: "exit code 2: command failed\ntrailing output",
		Error:  "exit status 2",
	})
	if strings.Contains(got, "Error: exit status") {
		t.Fatalf("the failure status was repeated: %q", got)
	}
	if !strings.HasPrefix(got, "exit code 2") || !strings.Contains(got, "trailing output") {
		t.Fatalf("the structured view was not kept: %q", got)
	}
}

// With no output there is nothing to carry the error, so it must survive.
func TestBashResultKeepsTheErrorWithoutOutput(t *testing.T) {
	var b BashTool
	got := b.TranslateResult(operation.Operation{
		Status: operation.StatusCanceled,
		Error:  "context canceled",
	})
	if !strings.Contains(got, "context canceled") {
		t.Fatalf("the error was dropped: %q", got)
	}
}
