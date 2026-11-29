//go:build !no_opencode_tls

package sessionstore

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"ceraa/internal/sessiondb"
)

// zstdEncode is a test-only encoder: production writes gzip now, but the
// migration fixtures still need payloads in the legacy zstd form to prove
// the decode side reads them.
func zstdEncode(b []byte) []byte {
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithWindowSize(64<<10))
	if err != nil {
		panic(err)
	}
	defer enc.Close()
	return enc.EncodeAll(b, nil)
}

// TestRecompressZstdRecords: the boot pass rewrites legacy zstd payloads as
// gzip in place, leaves anything else alone, and the rewritten records
// decode to the original bytes.
func TestRecompressZstdRecords(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	db, err := sessiondb.DB()
	if err != nil {
		t.Fatal(err)
	}
	// Fixtures above the 64-byte encode threshold: a payload too small to
	// benefit is left raw by design, and that passthrough is covered by
	// TestPayloadRoundTrip, not here.
	sessRaw := []byte(`{"id":"s1","version":3,"messages":[],"attempts":[{"id":"a1","kind":"fold","outcome":"succeeded","summary":"filler so this record clears the encode threshold"}]}`)
	msgRaw := []byte(`{"content":"a message long enough to clear the encode threshold for the recompression pass"}`)
	txn := db.NewTxn()
	txn.Set(sessiondb.SessKey("s1"), zstdEncode(sessRaw))
	txn.Set(msgLogKey("s1", 0), zstdEncode(msgRaw))
	txn.Set(sessiondb.SessKey("s2"), []byte(`{"id":"s2","version":3,"messages":[]}`))
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
	n, err := newFazeStorage().RecompressZstdRecords()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("recompressed %d records, want 2", n)
	}
	for _, tc := range []struct {
		key []byte
		raw []byte
	}{
		{sessiondb.SessKey("s1"), sessRaw},
		{msgLogKey("s1", 0), msgRaw},
	} {
		got, err := db.Get(tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(got, gzipMagic) {
			t.Fatalf("record not rewritten as gzip: %x", got[:4])
		}
		plain, err := decodePayload(got)
		if err != nil {
			t.Fatal(err)
		}
		if string(plain) != string(tc.raw) {
			t.Fatalf("content changed in rewrite: %q", plain)
		}
	}
	// The raw record must be untouched, and a second pass finds nothing.
	if got, err := db.Get(sessiondb.SessKey("s2")); err != nil || bytes.HasPrefix(got, gzipMagic) {
		t.Fatalf("raw record disturbed: %q %v", got, err)
	}
	if n, err := newFazeStorage().RecompressZstdRecords(); err != nil || n != 0 {
		t.Fatalf("second pass should be a no-op, got n=%d err=%v", n, err)
	}
}

// TestDecodePayloadRefusesZstd: the read path is gone. A legacy frame
// that somehow survives the boot pass is refused with a pointer to a
// default build, never decoded in place.
func TestDecodePayloadRefusesZstd(t *testing.T) {
	_, err := decodePayload(zstdEncode([]byte(`{"content":"a legacy record"}`)))
	if err == nil || !strings.Contains(err.Error(), "legacy zstd payload") {
		t.Fatalf("want the zstd-refusal error, got %v", err)
	}
}
