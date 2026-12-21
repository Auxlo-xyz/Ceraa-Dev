package sessionstore

import "testing"

// A terminal operation outcome is immutable: a late duplicate result
// cannot flip completed to failed.
func TestOperationTerminalImmutability(t *testing.T) {
	op := Operation{ID: "op", Status: StatusRunning}
	if !op.TransitionTo(StatusCompleted) {
		t.Fatal("running to completed refused")
	}
	if op.TransitionTo(StatusFailed) {
		t.Fatal("completed to failed allowed")
	}
	if op.Status != StatusCompleted {
		t.Fatalf("status = %q, want completed", op.Status)
	}
	for _, status := range []OperationStatus{StatusCompleted, StatusFailed, StatusCanceled, StatusUnknown, "canceled_unknown"} {
		if !status.IsTerminal() {
			t.Errorf("%q is not terminal", status)
		}
	}
	for _, status := range []OperationStatus{StatusPending, StatusRunning, ""} {
		if status.IsTerminal() {
			t.Errorf("%q is terminal", status)
		}
	}
}
