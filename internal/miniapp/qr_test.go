package miniapp

import (
	"strings"
	"testing"
)

// The pairing QR matrix for a known payload, pinned module for module.
// This exact grid was decoded back to the payload with an independent
// decoder (zxing) when the encoder landed, so a regression here means
// the phone camera would read something else, or nothing.
func TestQRMatrixPinned(t *testing.T) {
	grid, err := qrMatrix("HELLO")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"#######.##.#..#######",
		"#.....#..##.#.#.....#",
		"#.###.#..####.#.###.#",
		"#.###.#.#..#..#.###.#",
		"#.###.#.#...#.#.###.#",
		"#.....#.#.##..#.....#",
		"#######.#.#.#.#######",
		"........#####........",
		"#...#.######.#####..#",
		"...###..#.###..#.####",
		"#.##..#.#.##..###..#.",
		"###..#...#...##.#....",
		"..#.###..#..###...##.",
		"........###.###..#.##",
		"#######.##..##...#.#.",
		"#.....#....##..#...#.",
		"#.###.#.#..#..###.#.#",
		"#.###.#....##....#.##",
		"#.###.#..###..####...",
		"#.....#..#...##......",
		"#######.#...#####.#.#",
	}
	if len(grid) != len(want) {
		t.Fatalf("matrix is %d modules, want %d", len(grid), len(want))
	}
	for y, row := range grid {
		var b strings.Builder
		for _, dark := range row {
			if dark {
				b.WriteByte('#')
			} else {
				b.WriteByte('.')
			}
		}
		if b.String() != want[y] {
			t.Errorf("row %d = %s, want %s", y, b.String(), want[y])
		}
	}
}

// A realistic pairing payload fits, renders as SVG with a quiet zone,
// and an overlong payload is refused rather than truncated.
func TestQRSVGPairingPayload(t *testing.T) {
	payload := "ceraa://pair?host=https%3A%2F%2Fminiapp.krj7aqhn3ge3.opentunnel.xyz&token=abcDEF123-_abcDEF123-_abcDEF123-_abcDEF1234"
	svg, err := qrSVG(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(svg, "<svg") || !strings.Contains(svg, `viewBox="0 0 53 53"`) {
		t.Fatalf("svg head = %.80s", svg)
	}
	if _, err := qrSVG(strings.Repeat("x", 300)); err == nil {
		t.Fatal("overlong payload was not refused")
	}
}
