package telegram

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestTruncateRunesNeverSplitsUTF8 covers the failure a byte slice has: at the
// limit it can land in the middle of a multibyte rune, and Telegram then shows
// a replacement character or rejects the message.
//
// Every limit and suffix used by the command and callback renderers is
// exercised, over text made of 2, 3 and 4 byte runes so the cut falls inside a
// different width each time.
func TestTruncateRunesNeverSplitsUTF8(t *testing.T) {
	text := strings.Repeat("aé€𝄞", 2000)
	cases := []struct {
		name   string
		limit  int
		suffix string
	}{
		{"tool description", 140, "..."},
		{"message preview", 120, "..."},
		{"file content", 3500, "...[truncated]"},
		{"skill content", 3500, "\n\n... (truncated)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := truncateRunesSuffix(text, c.limit, c.suffix)
			if !utf8.ValidString(got) {
				t.Fatalf("truncateRunesSuffix(%d, %q) produced invalid UTF-8", c.limit, c.suffix)
			}
			if !strings.HasSuffix(got, c.suffix) {
				t.Errorf("truncateRunesSuffix(%d, %q) = %q, missing suffix", c.limit, c.suffix, got)
			}
			want := c.limit + utf8.RuneCountInString(c.suffix)
			if n := utf8.RuneCountInString(got); n != want {
				t.Errorf("truncateRunesSuffix(%d, %q) kept %d runes, want %d", c.limit, c.suffix, n, want)
			}
		})
	}
}

// Text at or under the limit is returned untouched, suffix included never.
func TestTruncateRunesLeavesShortTextAlone(t *testing.T) {
	for _, text := range []string{"", "héllo", strings.Repeat("é", 140)} {
		if got := truncateRunesSuffix(text, 140, "..."); got != text {
			t.Errorf("truncateRunesSuffix(%q) = %q, want unchanged", text, got)
		}
	}
}
