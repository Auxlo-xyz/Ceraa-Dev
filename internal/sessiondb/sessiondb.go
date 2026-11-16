// Package sessiondb owns Ceraa's single session database.
//
// One faze instance (the public gitlab.com/emperormk01/faze package) holds every channel's
// session state under namespaced keys:
//
//	wa\x00<bucket>\x00<key>  the WhatsApp signal store, the same bucket/key
//	                         pairs the bbolt store used, so the migration
//	                         from boltstore.go is a straight copy
//	tg\x00<name>             Telegram state (the MTProto session blob)
//	sess\x00<id>             saved conversations, one key per session id
//	sec\x00<name>            encrypted secrets (internal/secret)
//
// The engine flocks its data directory to one process, which is the shape
// bbolt already had for the WhatsApp store: the daemon is the writer, and a
// second process may open the database only while the daemon is not running.
// The daemon serves other processes over a local unix socket instead; see
// harness/sessionstore.
package sessiondb

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"ceraa/internal/paths"
	faze "gitlab.com/emperormk01/faze"
)

// Dir resolves the session database directory: CERAA_FAZE_DIR when set,
// else <data dir>/faze.
func Dir() string {
	if dir := os.Getenv("CERAA_FAZE_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(paths.DataDir(), "faze")
}

var (
	mu    sync.Mutex
	db    *faze.DB
	dbErr error
)

// DB opens the shared session database, once per process. Commits are
// durable by default (fdatasync per commit), matching the bbolt store this
// replaces. When CERAA_FAZE_KEY is set, every file the engine writes is
// sealed at rest under that key material; unset keeps the database
// plaintext, the same posture the bbolt file had. A failed open is not
// cached: the next call retries, so a transient lock conflict (another
// process holding the directory) can clear.
func DB() (*faze.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	if db == nil {
		enc, err := encryptionConfig()
		if err != nil {
			return nil, err
		}
		db, dbErr = faze.Open(faze.Options{Dir: Dir(), Encryption: enc})
	}
	if dbErr != nil {
		return nil, dbErr
	}
	return db, nil
}

// Close releases the shared handle. Only the daemon's teardown calls it;
// stores built on top hold no ownership and their Close is a no-op.
func Close() error {
	mu.Lock()
	defer mu.Unlock()
	if db == nil {
		return nil
	}
	err := db.Close()
	db, dbErr = nil, nil
	return err
}

func encryptionConfig() (*faze.EncryptionConfig, error) {
	key := os.Getenv("CERAA_FAZE_KEY")
	if key == "" {
		return nil, nil
	}
	cfg, err := faze.NewEncryptionConfig([]byte(key))
	if err != nil {
		return nil, errors.New("sessiondb: bad CERAA_FAZE_KEY")
	}
	return cfg, nil
}

// The namespaces. Each prefix ends in a NUL separator, so bucket names,
// keys and session ids may contain any byte without ambiguity, and every
// scan bounds with the successor of that separator byte.

func waPrefix(bkt []byte) []byte {
	return append(append([]byte("wa\x00"), bkt...), 0)
}

// WaKey builds a WhatsApp store key: wa\x00<bucket>\x00<key>.
func WaKey(bkt, key []byte) []byte {
	return append(waPrefix(bkt), key...)
}

// WaBounds returns the scan range covering one WhatsApp bucket.
func WaBounds(bkt []byte) (start, end []byte) {
	return waPrefix(bkt), append(append([]byte("wa\x00"), bkt...), 0x01)
}

// TgKey builds a Telegram state key: tg\x00<name>.
func TgKey(name string) []byte {
	return append([]byte("tg\x00"), name...)
}

// SessKey builds a conversation key: sess\x00<id>.
func SessKey(id string) []byte {
	return append([]byte("sess\x00"), id...)
}

// SessBounds returns the scan range covering every saved conversation.
func SessBounds() (start, end []byte) {
	return []byte("sess\x00"), []byte("sess\x01")
}

// SecKey builds a secret key: sec\x00<name>.
func SecKey(name string) []byte {
	return append([]byte("sec\x00"), name...)
}

// SecBounds returns the scan range covering every stored secret.
func SecBounds() (start, end []byte) {
	return []byte("sec\x00"), []byte("sec\x01")
}

// SessMetaKey builds a conversation metadata key: smt\x00<id>. It lives in
// its own namespace so a List scan over SessBounds never picks it up.
func SessMetaKey(id string) []byte {
	return append([]byte("smt\x00"), id...)
}

// SessMetaBounds returns the scan range covering conversation metadata.
func SessMetaBounds() (start, end []byte) {
	return []byte("smt\x00"), []byte("smt\x01")
}
