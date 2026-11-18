package coordinator

import (
	"strings"
	"testing"
	"time"

	"ceraa/internal/config"
)

func TestMemoryBlockDedupsAndAgesBackIn(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir, query string) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 3, At: time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC), Summary: "s"}, Score: 2, Topic: "streamleap cutover"},
		}
	}
	first := m.blockFor("dir", "what about the cutover")
	if !strings.Contains(first, "<related-memory>") || !strings.Contains(first, "1 memory match") {
		t.Fatalf("bad block: %q", first)
	}
	if !strings.Contains(first, "- tg-a 2026-11-18: streamleap cutover") {
		t.Fatalf("missing topic line: %q", first)
	}
	if !strings.Contains(first, "use recall to see full details") {
		t.Fatalf("missing recall pointer: %q", first)
	}
	for i := 0; i < memoryCooldownTurns-1; i++ {
		if got := m.blockFor("dir", "similar again"); got != "" {
			t.Fatalf("repeat surfaced within the cooldown: %q", got)
		}
	}
	if got := m.blockFor("dir", "again after the cooldown"); got == "" {
		t.Fatal("the memory never aged back in")
	}
}

func TestMemoryBlockPluralAndCap(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir, query string) []config.MemoryMatch {
		return []config.MemoryMatch{
			{Doc: config.MemoryDoc{SessionID: "tg-a", Seq: 1, Summary: "one"}, Score: 3, Topic: "one"},
			{Doc: config.MemoryDoc{SessionID: "tg-b", Seq: 2, Summary: "two"}, Score: 2, Topic: "two"},
			{Doc: config.MemoryDoc{SessionID: "tg-c", Seq: 3, Summary: "three"}, Score: 1, Topic: "three"},
		}
	}
	got := m.blockFor("dir", "anything")
	if !strings.Contains(got, "3 memories match") {
		t.Fatalf("bad plural block: %q", got)
	}
	if strings.Count(got, "\n- ") != 3 {
		t.Fatalf("expected three topic lines: %q", got)
	}
}

func TestMemoryBlockSilentWithoutMatches(t *testing.T) {
	m := newMemoryMatcher()
	m.matchFn = func(dir, query string) []config.MemoryMatch { return nil }
	if got := m.blockFor("dir", "anything"); got != "" {
		t.Fatalf("expected silence, got %q", got)
	}
}
