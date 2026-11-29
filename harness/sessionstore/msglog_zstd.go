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

// zstdDecode reads the legacy zstd form, passing raw payloads through
// untouched. Decoder only: the encoder side of klauspost/zstd is gone,
// so the persistent encoder heap died with it.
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
