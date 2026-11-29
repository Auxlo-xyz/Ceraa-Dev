//go:build no_opencode_tls

package sessionstore

import (
	"bytes"
	"fmt"
)

// zstdDecode is the size-capped stand-in: a build tagged no_opencode_tls
// carries no zstd code at all, so the boot recompression pass cannot
// convert legacy frames here. Records stay untouched; the pass logs a
// warning per record, and a read of one refuses with a pointer to a
// default build.
func zstdDecode(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, zstdMagic) {
		return b, nil
	}
	return nil, fmt.Errorf("legacy zstd payload and this build has no zstd decoder (built with -tags no_opencode_tls)")
}
