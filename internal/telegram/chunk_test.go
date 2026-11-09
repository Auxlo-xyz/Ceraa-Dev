package telegram

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestChunkByBytes(t *testing.T) {
	cases := []struct {
		name string
		text string
		max  int
	}{
		{"short", "hello", 10},
		{"ascii lines", strings.Repeat("line\n", 100), 37},
		{"two-byte runes", strings.Repeat("é", 500), 13},
		{"astral runes", strings.Repeat("\U0001F642", 300), 7},
		{"mixed", strings.Repeat("\U0001F642ok\n", 200), 11},
		{"one huge rune run", strings.Repeat("\U0001F642", 50), 3},
	}
	for _, tc := range cases {
		chunks := chunkByBytes(tc.text, tc.max)
		var joined strings.Builder
		for i, chunk := range chunks {
			joined.WriteString(chunk)
			if len(chunk) > tc.max && !(tc.max < utf8.UTFMax && len(chunk) <= utf8.UTFMax) {
				// The one allowed overage is a single rune wider than the
				// cap, which cannot be split.
				t.Errorf("%s: chunk %d is %d bytes, over %d", tc.name, i, len(chunk), tc.max)
			}
			if !utf8.ValidString(chunk) {
				t.Errorf("%s: chunk %d is not valid UTF-8", tc.name, i)
			}
		}
		if joined.String() != tc.text {
			t.Errorf("%s: reassembly mismatch", tc.name)
		}
	}
}

func TestChunkTelegramPlain(t *testing.T) {
	cases := []struct {
		name string
		text string
		max  int
	}{
		{"short", "hello", 4000},
		{"ascii", strings.Repeat("word ", 1200), 4000},
		{"emoji heavy", strings.Repeat("\U0001F642", 1500) + "tail", 4000},
		{"mixed", strings.Repeat("ascii \U0001F642", 1800), 4000},
	}
	for _, tc := range cases {
		chunks := chunkTelegramPlain(tc.text, tc.max)
		var joined strings.Builder
		for i, chunk := range chunks {
			if units := utf16Units(chunk); units > tc.max {
				t.Errorf("%s: chunk %d has %d code units, over %d", tc.name, i, units, tc.max)
			}
			joined.WriteString(chunk)
		}
		if joined.String() != tc.text {
			t.Errorf("%s: reassembly mismatch", tc.name)
		}
	}
}
