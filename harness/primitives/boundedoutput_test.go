package primitives

import (
	"fmt"
	"strings"
	"testing"
)

// numberedOutput builds n bytes whose content is position dependent, so a
// duplicated or dropped middle cannot hide the way it would in a run of one
// repeated byte.
func numberedOutput(n int) string {
	var b strings.Builder
	for b.Len() < n {
		fmt.Fprintf(&b, "%08d", b.Len())
	}
	return b.String()[:n]
}

func TestBoundedOutputFiveThousandBytesIsVerbatim(t *testing.T) {
	want := numberedOutput(5000)
	out := newBoundedOutput(4096, 4096)
	// Split writes, as a pipe delivers them: the overlap math must hold
	// across chunk boundaries, not only for one big write.
	for _, chunk := range []string{want[:1000], want[1000:4097], want[4097:]} {
		if _, err := out.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if out.Truncated() {
		t.Fatal("5,000 bytes fits the 4,096 head plus 4,096 tail budget; Truncated must be false")
	}
	if got := out.String(); got != want {
		t.Fatalf("String() = %d bytes, want the 5,000-byte output verbatim with no duplicated middle", len(got))
	}
}

func TestBoundedOutputBoundaries(t *testing.T) {
	for _, n := range []int{0, 1, 4096, 4097, 8192} {
		want := numberedOutput(n)
		out := newBoundedOutput(4096, 4096)
		if _, err := out.Write([]byte(want)); err != nil {
			t.Fatal(err)
		}
		if out.Truncated() {
			t.Errorf("%d bytes: Truncated = true, want false", n)
		}
		if got := out.String(); got != want {
			t.Errorf("%d bytes: String() returned %d bytes, want verbatim", n, len(got))
		}
	}

	want := numberedOutput(8193)
	out := newBoundedOutput(4096, 4096)
	if _, err := out.Write([]byte(want)); err != nil {
		t.Fatal(err)
	}
	if !out.Truncated() {
		t.Fatal("8,193 bytes exceeds head plus tail; Truncated must be true")
	}
	got := out.String()
	if !strings.HasPrefix(got, want[:4096]) || !strings.HasSuffix(got, want[len(want)-4096:]) {
		t.Fatal("truncated output must carry the first and last 4,096 bytes")
	}
	if !strings.Contains(got, "...[output truncated]...") {
		t.Fatal("truncated output must carry the truncation marker")
	}
}
