package textutil

import (
	"strings"
	"testing"
)

func TestStripInjectedBlocksRecentSessions(t *testing.T) {
	text := "<recent-sessions>\n- session:x \"T\"\n</recent-sessions>\n\n<related-memory>\n1 memory match\n</related-memory>\n\n<memory>fold summary</memory>\n\n<conversation-checkpoint>\n<memory>legacy fold</memory>\n</conversation-checkpoint>\n\nreal words"
	got := strings.TrimSpace(StripInjectedBlocks(text))
	if got != "real words" {
		t.Fatalf("strip left %q", got)
	}
}
