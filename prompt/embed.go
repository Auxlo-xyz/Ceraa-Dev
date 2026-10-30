package prompt

import (
	_ "embed"

	"ceraa/internal/gzembed"
)

// System is the prompt compiled into released binaries.
//
// The source remains in prompt/system.txt so it can be reviewed and changed,
// but runtime no longer depends on a sidecar file. The shipped copy is
// gzipped to keep the binary small and is decompressed at startup.
//
//go:embed system.txt.gz
var systemGz []byte

// System is the decompressed prompt, ready at startup.
var System = gzembed.Decompress(systemGz)
