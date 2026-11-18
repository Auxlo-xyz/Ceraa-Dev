package config

import (
	"strings"
	"testing"
	"time"
)

func memoryDoc(id string, seq int, summary string) MemoryDoc {
	return MemoryDoc{SessionID: id, Seq: seq, At: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC), Summary: summary}
}

func TestMemoryMatchRanksTheRightSummary(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "Planned the og3.6 streamleap cutover: new provider config, fallback ordering, and the swap plan."),
		memoryDoc("tg-b", 2, "Rebuilt the bot after the sandbox recycle: watchdog restart, pid checks, and the poller fix."),
		memoryDoc("tg-c", 3, "Discussed the audiobook noise floor targets and the easy mode then aggressive mode detector order."),
	}
	ix := BuildMemoryIndex(docs)
	matches := ix.Match("what did we decide about the streamleap cutover")
	if len(matches) == 0 {
		t.Fatal("expected a match")
	}
	if matches[0].Doc.SessionID != "tg-a" {
		t.Fatalf("wrong top match: %s", matches[0].Doc.SessionID)
	}
}

func TestMemoryMatchStaysSilentWhenNothingFits(t *testing.T) {
	ix := BuildMemoryIndex([]MemoryDoc{
		memoryDoc("tg-a", 1, "Rebuilt the bot after the sandbox recycle: watchdog restart and pid checks."),
	})
	if got := ix.Match("what is the weather tomorrow"); len(got) != 0 {
		t.Fatalf("expected silence, got %d matches", len(got))
	}
}

func TestMemoryMatchSingleSharedTermIsNotAMemory(t *testing.T) {
	ix := BuildMemoryIndex([]MemoryDoc{
		memoryDoc("tg-a", 1, "The kern deploy plan and its build steps."),
	})
	if got := ix.Match("kern"); len(got) != 0 {
		t.Fatalf("a single shared word must not surface a memory, got %d", len(got))
	}
}

func TestMemoryMatchCapsTheList(t *testing.T) {
	docs := []MemoryDoc{
		memoryDoc("tg-a", 1, "deploy release steps for the web tier with extra words alpha"),
		memoryDoc("tg-b", 2, "deploy release steps for the cli tier with extra words beta"),
		memoryDoc("tg-c", 3, "deploy release steps for the bot tier with extra words gamma"),
		memoryDoc("tg-d", 4, "deploy release steps for the docs tier with extra words delta"),
	}
	ix := BuildMemoryIndex(docs)
	got := ix.Match("deploy release walkthrough")
	if len(got) != maxMemoryMatches {
		t.Fatalf("expected %d matches, got %d", maxMemoryMatches, len(got))
	}
}

func TestMemoryTopicTruncatesAndSkipsHeadings(t *testing.T) {
	long := strings.Repeat("streamleap cutover planning notes ", 10)
	if got := memoryTopic("# Header\n" + long); !strings.HasSuffix(got, "...") || len([]rune(got)) > memoryTopicMax+3 {
		t.Fatalf("topic not truncated: %q", got)
	}
	if got := memoryTopic("first line\nsecond line"); got != "first line" {
		t.Fatalf("wrong topic line: %q", got)
	}
}
