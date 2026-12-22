// Package sessiondb owns Ceraa's single session database.
//
// One faze instance (the public gitlab.com/emperormk01/faze package) holds every channel's
// session state under namespaced keys:
//
//	tg\x00<name>             Telegram state (the MTProto session blob)
//	sess\x00<id>             saved conversations, one key per session id
//	sec\x00<name>            encrypted secrets (internal/secret)
//
// The engine flocks its data directory to one process: the daemon is the
// writer, and a second process may open the database only while the daemon is
// not running.
// The daemon serves other processes over a local unix socket instead; see
// harness/sessionstore.
package sessiondb

import (
	"ceraa/internal/envs"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	faze "ceraa/internal/fazeffi"
	"ceraa/internal/paths"
)

// Dir resolves the session database directory: CERAA_FAZE_DIR when set,
// else <session dir>/faze, so the database lives inside the one session
// root every other store path derives from.
func Dir() string {
	if dir := envs.Raw("CERAA_FAZE_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(paths.SessionDir(), "faze")
}

// migrateLegacyDir moves a pre-unification database at <data dir>/faze
// into Dir() on first open. The rename is atomic on one filesystem, and
// the daemon's database handles are close-on-exec, so the exec restart
// that first runs this code holds no lock on the old directory. When the
// new home already holds a database the legacy tree is left untouched
// for manual recovery rather than overwritten.
func migrateLegacyDir() error {
	if dir := strings.TrimSpace(envs.Raw("CERAA_FAZE_DIR")); dir != "" {
		return nil
	}
	legacy := filepath.Join(paths.DataDir(), "faze")
	now := Dir()
	if legacy == now {
		return nil
	}
	fi, err := os.Stat(legacy)
	if err != nil || !fi.IsDir() {
		return nil
	}
	if entries, err := os.ReadDir(now); err == nil && len(entries) > 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(now), 0o700); err != nil {
		return err
	}
	if err := os.Rename(legacy, now); err != nil {
		return fmt.Errorf("sessiondb: move legacy database %s to %s: %w", legacy, now, err)
	}
	return nil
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
// plaintext, the same posture the bbolt file had. That plaintext default
// is a documented deferral, not an oversight: turning encryption on for
// an existing plaintext database is a migration (the engine cannot open
// a plaintext store with a key, or a sealed store without one), so the
// switch stays an explicit operator decision made on a fresh directory
// or through a future export/import migration, never a silent flip that
// orphans a live install. Until then the directory is the protection:
// it is created and tightened to 0700 before the engine opens it, so
// the engine never creates it at a wider mode and no other local account
// can read the files inside, whatever mode the engine gives them.
// A failed open is not cached: the next call retries, so a transient
// lock conflict (another process holding the directory) can clear.
func DB() (*faze.DB, error) {
	mu.Lock()
	defer mu.Unlock()
	if db == nil {
		if err := migrateLegacyDir(); err != nil {
			return nil, err
		}
		enc, err := encryptionConfig()
		if err != nil {
			return nil, err
		}
		if err := prepareDir(Dir()); err != nil {
			return nil, err
		}
		db, dbErr = faze.Open(faze.Options{Dir: Dir(), Encryption: enc})
		if dbErr == nil {
			tightenTree(Dir())
		}
	}
	if dbErr != nil {
		return nil, dbErr
	}
	return db, nil
}

// Peek returns the shared handle when this process already opened it,
// without opening (or creating) anything. Callers that only need to
// inspect the store, and must not found one as a side effect, use it
// before falling back to a direct open.
func Peek() (*faze.DB, bool) {
	mu.Lock()
	defer mu.Unlock()
	return db, db != nil
}

// SecretEntryCount counts live sec-namespace entries without founding
// a database: an already-open shared handle is scanned as-is, an
// existing database directory is opened directly and closed, and a
// missing or empty directory counts zero. The pre-unification
// <data dir>/faze tree counts when the current directory holds no
// database yet, because that is where the entries still live until
// DB() migrates it.
func SecretEntryCount() (int, error) {
	if handle, ok := Peek(); ok {
		return countSecEntries(handle)
	}
	dir := Dir()
	if !dirHasEntries(dir) {
		legacy := filepath.Join(paths.DataDir(), "faze")
		if legacy != dir && dirHasEntries(legacy) {
			dir = legacy
		} else {
			return 0, nil
		}
	}
	enc, err := encryptionConfig()
	if err != nil {
		return 0, err
	}
	handle, err := faze.Open(faze.Options{Dir: dir, Encryption: enc})
	if err != nil {
		return 0, err
	}
	defer handle.Close()
	return countSecEntries(handle)
}

func dirHasEntries(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

func countSecEntries(handle *faze.DB) (int, error) {
	ents, err := handle.Scan(SecBounds())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		if !e.IsTomb() {
			n++
		}
	}
	return n, nil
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

// prepareDir creates the database directory private before the engine
// sees it. Creating it here, at 0700, closes the race where the engine created it at the process umask
// and another local account read plaintext records in the window before
// anything chmodded it. A symlinked database dir is refused for the
// same reason the snapshot store refuses one.
func prepareDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("sessiondb: database dir is a symlink")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	return nil
}

// tightenTree chmods existing database files to 0600 and directories to
// 0700. Best effort: the 0700 directory already bounds who can reach
// them, and a file the engine holds open must not fail the open.
func tightenTree(dir string) {
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(path, 0o700)
		} else if info.Mode().IsRegular() {
			_ = os.Chmod(path, 0o600)
		}
		return nil
	})
}

func encryptionConfig() (*faze.EncryptionConfig, error) {
	key := envs.Raw("CERAA_FAZE_KEY")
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

// DeletedStatsKey builds the deleted-stats tally key: dstats\x00v1. It lives
// in its own namespace so session and metadata scans never pick it up: the
// delete path folds a deleted session's final totals into this one record
// before erasing the session, and the activity board adds it to its totals.
func DeletedStatsKey() []byte {
	return []byte("dstats\x00v1")
}
