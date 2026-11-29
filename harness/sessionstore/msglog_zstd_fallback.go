//go:build no_opencode_tls

package sessionstore

import (
	"bytes"
	"fmt"
)

// zstdDecode is the size-capped stand-in for the legacy zstd reader: a
// build tagged no_opencode_tls carries no zstd decoder, so a record that
// still holds a zstd frame cannot be read or migrated here. Fresh installs
// and any store that ran the gzip recompression pass have none; the error
// says exactly what is missing.
func zstdDecode(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, zstdMagic) {
		return b, nil
	}
	return nil, fmt.Errorf("zstd payload but this build has no zstd decoder (built with -tags no_opencode_tls)")
}
