package textutil

import (
	"strings"
	"testing"
)

func TestStripGoalNarration(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"announced then real work", "Continuing the active goal. Fixing the parser now.", "Fixing the parser now."},
		{"will continue autonomously", "I will continue autonomously. Next: push the fix.", "Next: push the fix."},
		{"mid-text announcement", "Done with tests. Let me continue working on the goal. Next: push.", "Done with tests. Next: push."},
		{"partial streaming head", "Continuing the active goal", ""},
		{"only narration", "Continuing the goal.", ""},
		{"bullet narration", "- Continuing the active goal.\nReal text follows.", "Real text follows."},
		{"back to the goal", "Back to the goal. Checking the logs.", "Checking the logs."},
		{"resuming", "Resuming the active goal now. Checking the logs.", "Checking the logs."},
		{"keep working toward", "Keep working toward the goal. Checking the logs.", "Checking the logs."},
		{"still continuing", "Still continuing on the goal. Checking the logs.", "Checking the logs."},
		{"ll continue autonomously", "I'll continue autonomously with the fix.", ""},
		{"legitimate mention kept", "The team is continuing the goal of cutting latency.", "The team is continuing the goal of cutting latency."},
		{"other continuing kept", "Continuing to monitor the deploy.", "Continuing to monitor the deploy."},
		{"version numbers kept", "Version 1.5 ships today. Continuing to monitor.", "Version 1.5 ships today. Continuing to monitor."},
		{"no narration unchanged", "Fixed the parser.\nAll tests pass.", "Fixed the parser.\nAll tests pass."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.TrimSpace(StripGoalNarration(tc.in))
			if got != tc.want {
				t.Fatalf("StripGoalNarration(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
