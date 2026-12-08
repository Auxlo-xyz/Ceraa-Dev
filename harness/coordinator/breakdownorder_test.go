package coordinator

import (
	"testing"

	"ceraa/harness/llm"
)

// Provider figures are taken as reported. No local prompt count is made or
// compared against them, so there is no ordering for a reconciliation to get
// wrong: the reported input is preserved verbatim and LocalInput stays zero.
func TestProviderFiguresAreTakenAsReported(t *testing.T) {
	reported := llm.UsageInfo{InputTokens: 71_162, CachedInputTokens: 71_119}

	trust := llm.ReconcileUsage(reported)
	if !trust.Trusted {
		t.Fatalf("provider figures were marked untrusted: %s", trust.Note)
	}
	if trust.Reported != reported.InputTokens {
		t.Errorf("reported = %d, want %d", trust.Reported, reported.InputTokens)
	}
	if trust.LocalInput != 0 {
		t.Errorf("LocalInput = %d, want 0 (no local count is made)", trust.LocalInput)
	}
}
