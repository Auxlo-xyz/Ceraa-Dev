package sessiontombstone

// Deleted-session tombstones stop asynchronous derived writers (note
// learning, claim extraction) from resurrecting memory for a session
// after cascade delete has scrubbed it. Only a hash of the session id
// is kept, never content, so the tombstone itself cannot leak what was
// deleted. Session ids are unique per conversation, so a tombstone
// never blocks a future session.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// FileName is the tombstone log name inside a store directory.
const FileName = "deleted-sessions.jsonl"

var mu sync.Mutex

// Key is the stable hash naming one session in derived stores that
// must not carry the raw id (tool-output spools).
func Key(id string) string { return hashID(id) }

func hashID(id string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(id)))
	return hex.EncodeToString(sum[:])
}

// Path is the tombstone log inside dir.
func Path(dir string) string {
	return filepath.Join(dir, FileName)
}

// Mark records id as deleted in the log at path. Idempotent.
func Mark(path, id string) error {
	id = strings.TrimSpace(id)
	if path == "" || id == "" {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if isLocked(path, id) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(hashID(id) + "\n"); err != nil {
		return err
	}
	return f.Sync()
}

// Is reports whether id is tombstoned in the log at path.
func Is(path, id string) bool {
	if path == "" || strings.TrimSpace(id) == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	return isLocked(path, id)
}

func isLocked(path, id string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	want := hashID(id)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == want {
			return true
		}
	}
	return false
}

// Clear removes id's tombstone. A fixed session id that is reused for
// a fresh conversation (the mini app web session, a legacy chat-id
// session) must not stay blocked forever: the new run clears the
// tombstone when it recreates the record.
func Clear(path, id string) error {
	if path == "" || strings.TrimSpace(id) == "" {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	want := hashID(id)
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" || strings.TrimSpace(line) == want {
			continue
		}
		kept = append(kept, strings.TrimSpace(line))
	}
	if len(kept) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(kept, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
