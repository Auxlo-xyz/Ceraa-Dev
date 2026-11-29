//go:build no_opencode_tls

package sessionstore

import (
	"strings"
	"testing"
)

// TestZstdFallbackRefusesFrame: the tagged build carries no zstd code, so
// both the read path and the boot pass refuse a legacy frame and point at
// a default build instead.
func TestZstdFallbackRefusesFrame(t *testing.T) {
	frame := append(append([]byte{}, zstdMagic...), 0x00)
	_, err := decodePayload(frame)
	if err == nil || !strings.Contains(err.Error(), "legacy zstd payload") {
		t.Fatalf("want the zstd-refusal error, got %v", err)
	}
	if _, err := zstdDecode(frame); err == nil || !strings.Contains(err.Error(), "no zstd decoder") {
		t.Fatalf("want the no-decoder error from the pass, got %v", err)
	}
}
