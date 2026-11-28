// Package textutil holds the small truncation helpers the renderers and
// reports share. Runes for what a human reads (a caption, a status line),
// bytes for what a protocol or log ceiling measures.
package textutil

import (
	"strings"
	"unicode/utf8"
)

// TruncateRunes cuts text to max runes total, with ellipsis standing in for
// what was cut. An empty ellipsis is a hard cut. Surrounding whitespace is
// not touched; use TrimTruncateRunes for that.
func TruncateRunes(text string, max int, ellipsis string) string {
	runes := []rune(text)
	if max <= 0 || len(runes) <= max {
		return text
	}
	keep := max - len([]rune(ellipsis))
	if keep < 0 {
		keep = 0
	}
	return string(runes[:keep]) + ellipsis
}

// TrimTruncateRunes trims surrounding whitespace first, then truncates.
func TrimTruncateRunes(text string, max int, ellipsis string) string {
	return TruncateRunes(strings.TrimSpace(text), max, ellipsis)
}

// TruncateBytes cuts text to max bytes total, with suffix standing in for
// what was cut. The cut lands on a rune boundary, so a multibyte character
// is never split in half.
func TruncateBytes(text string, max int, suffix string) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	keep := max - len(suffix)
	if keep < 0 {
		keep = 0
	}
	for keep > 0 && !utf8.ValidString(text[:keep]) {
		keep--
	}
	return text[:keep] + suffix
}

// TrimTruncateBytes trims surrounding whitespace first, then truncates.
func TrimTruncateBytes(text string, max int, suffix string) string {
	return TruncateBytes(strings.TrimSpace(text), max, suffix)
}
