//go:build !no_opencode_tls

package sessionstore

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"ceraa/internal/logger"
)

var (
	zstdDecOnce sync.Once
	zstdDec     *zstd.Decoder
)

// zstdDecode decodes a legacy zstd payload for the boot recompression
// pass alone. The read path is gone (decodePayload refuses a frame), so
// the decoder is constructed only when a store still holds zstd frames,
// and this pass is the sole route those records have back to readable
// gzip.
func zstdDecode(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, zstdMagic) {
		return b, nil
	}
	zstdDecOnce.Do(func() {
		dec, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(2))
		if err != nil {
			logger.Get().Warn("sessionstore: zstd decoder unavailable: " + err.Error())
			return
		}
		zstdDec = dec
	})
	if zstdDec == nil {
		return nil, fmt.Errorf("zstd payload but no decoder")
	}
	out, err := zstdDec.DecodeAll(b, nil)
	if err != nil {
		return nil, fmt.Errorf("decode zstd payload: %w", err)
	}
	return out, nil
}
