package textutil

import "testing"

func TestTruncateRunes(t *testing.T) {
	if got := TruncateRunes("hello", 10, "..."); got != "hello" {
		t.Fatalf("short text changed: %q", got)
	}
	if got := TruncateRunes("hello", 5, "..."); got != "hello" {
		t.Fatalf("exact length changed: %q", got)
	}
	if got := TruncateRunes("hello world", 8, "..."); got != "hello..." {
		t.Fatalf("got %q", got)
	}
	if got := TruncateRunes("hello", 2, "..."); got != "..." {
		t.Fatalf("max smaller than ellipsis: %q", got)
	}
	if got := TruncateRunes("héllo wörld", 6, "…"); got != "héllo…" {
		t.Fatalf("rune cut: %q", got)
	}
}

func TestTrimTruncateRunes(t *testing.T) {
	if got := TrimTruncateRunes("  hello  ", 10, "..."); got != "hello" {
		t.Fatalf("got %q", got)
	}
	if got := TrimTruncateRunes("  hello world  ", 8, "..."); got != "hello..." {
		t.Fatalf("got %q", got)
	}
}

func TestTruncateBytes(t *testing.T) {
	if got := TruncateBytes("abcdef", 10, "..."); got != "abcdef" {
		t.Fatalf("got %q", got)
	}
	if got := TruncateBytes("abcdef", 6, "..."); got != "abcdef" {
		t.Fatalf("got %q", got)
	}
	if got := TruncateBytes("abcdef", 5, "..."); got != "ab..." {
		t.Fatalf("got %q", got)
	}
	// The cut never splits a multibyte rune.
	if got := TruncateBytes("héllo wörld", 8, "..."); got != "héll..." {
		t.Fatalf("split rune: %q", got)
	}
}
