package telegram

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Telegram's editMessageText cap is 4096 UTF-16 code units, and an astral rune
// such as an emoji is two of them. A rune-counted budget let an emoji-heavy
// preview through at twice the real size, so the truncators have to count the
// same units the API does.
func TestTruncateStreamCountsUTF16Units(t *testing.T) {
	input := strings.Repeat("😀", 5000)
	got := truncateStream(input)

	if units := utf16Units(got); units > streamPreviewLimit {
		t.Errorf("truncated stream is %d UTF-16 units, want at most %d", units, streamPreviewLimit)
	}
	if !strings.HasPrefix(got, "...") {
		t.Error("a truncated stream does not report that text is missing")
	}
	if !strings.HasSuffix(input, strings.TrimPrefix(got, "...")) {
		t.Error("the kept text is not the tail of the stream")
	}
	if !utf8.ValidString(got) {
		t.Error("truncation split a rune")
	}
}

func TestTruncateThoughtCountsUTF16Units(t *testing.T) {
	input := strings.Repeat("😀", 5000)
	got := truncateThought(input)

	if units := utf16Units(got); units > streamPreviewLimit {
		t.Errorf("truncated thought is %d UTF-16 units, want at most %d", units, streamPreviewLimit)
	}
	if !strings.HasPrefix(input, strings.TrimSuffix(got, "...")) {
		t.Error("the kept text is not the opening of the thought")
	}
	if !strings.HasSuffix(got, "...") {
		t.Error("a truncated thought does not mark the dropped tail")
	}
	if !utf8.ValidString(got) {
		t.Error("truncation split a rune")
	}
}

// The unit budget must not change what already fit: plain ASCII is one unit per
// rune, so a full budget still yields exactly streamPreviewLimit characters.
func TestTruncateStreamKeepsASCIIBehaviour(t *testing.T) {
	got := truncateStream(strings.Repeat("x", 5000))
	if runes := len([]rune(got)); runes != streamPreviewLimit {
		t.Errorf("length = %d runes, want %d", runes, streamPreviewLimit)
	}
	if units := utf16Units(got); units != streamPreviewLimit {
		t.Errorf("length = %d UTF-16 units, want %d", units, streamPreviewLimit)
	}
}

func TestTruncatorsLeaveShortTextAlone(t *testing.T) {
	for _, value := range []string{"short", "😀 emoji text", ""} {
		if got := truncateStream(value); got != value {
			t.Errorf("truncateStream(%q) = %q, want unchanged", value, got)
		}
		if got := truncateThought(value); got != value {
			t.Errorf("truncateThought(%q) = %q, want unchanged", value, got)
		}
	}
}

// The long-answer branch chunks by UTF-8 bytes, but the plain edit it falls
// back to is capped in UTF-16 units. One 30000-byte chunk of emoji is 15000
// units, so the fallback has to go through sendPlainFallback rather than a
// single edit, and the preview has to be retired once it does.
func TestByteChunkCanExceedEditCapInUnits(t *testing.T) {
	chunks := chunkByBytes(strings.Repeat("😀", 10000), telegramRichMessageLimit)
	if len(chunks) < 2 {
		t.Fatalf("expected the answer to split into chunks, got %d", len(chunks))
	}
	if units := utf16Units(chunks[0]); units <= 4096 {
		t.Errorf("first chunk is %d UTF-16 units; this test only matters when a chunk exceeds the edit cap", units)
	}
}
