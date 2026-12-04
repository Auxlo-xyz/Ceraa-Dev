package telegram

import (
	"strings"
	"testing"
)

func TestSendChunksForKeyboardEmoji(t *testing.T) {
	text := strings.Repeat("\U0001F600", 5000) // 10000 UTF-16 code units
	chunks := sendChunksForKeyboard(text)
	if len(chunks) < 2 {
		t.Fatalf("expected the 10000-unit text to split, got %d chunk(s)", len(chunks))
	}
	var joined strings.Builder
	for i, chunk := range chunks {
		if units := utf16Units(chunk); units > 4096 {
			t.Errorf("chunk %d has %d UTF-16 units, over 4096", i, units)
		}
		joined.WriteString(chunk)
	}
	if joined.String() != text {
		t.Error("reassembly mismatch")
	}
}

func TestSendChunksForKeyboardShort(t *testing.T) {
	cases := []string{
		"",
		"hello",
		strings.Repeat("a", 4000),
		strings.Repeat("\U0001F600", 2000), // exactly 4000 units
	}
	for _, text := range cases {
		chunks := sendChunksForKeyboard(text)
		if len(chunks) != 1 || chunks[0] != text {
			t.Errorf("text of %d units: got %d chunk(s), want the text unchanged as one", utf16Units(text), len(chunks))
		}
	}
}
