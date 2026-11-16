package sessionstore

// storage.go abstracts where session records live. Two backends share one
// Store: the file layout this package started with, and faze, the shared
// session database (internal/sessiondb). The session record and the runtime
// documents that used to sit beside it as files (the dedup journal,
// instruction caches, goals, archives) live in faze; their legacy files
// survive only as one-time import sources.

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/internal/logger"
	"ceraa/internal/sessiondb"
	faze "gitlab.com/emperormk01/faze"
)

// storage is the record-level backend a Store is built over.
type storage interface {
	// Load returns the record bytes, or os.ErrNotExist when there is none.
	Load(id string) ([]byte, error)
	Save(id string, data []byte) error
	Delete(id string) error
	Exists(id string) bool
	Modified(id string) (time.Time, error)
	List() ([]string, error)
}

// fileStorage keeps the record in <dir>/<id>.json, atomically replaced.
type fileStorage struct{ dir string }

func (f fileStorage) path(id string) string { return filepath.Join(f.dir, id+".json") }

func (f fileStorage) Load(id string) ([]byte, error) {
	return os.ReadFile(f.path(id))
}

func (f fileStorage) Save(id string, data []byte) error {
	return atomicWriteFile(f.path(id), data, 0o644)
}

func (f fileStorage) Delete(id string) error {
	if err := os.Remove(f.path(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete session %s: %w", id, err)
	}
	return nil
}

func (f fileStorage) Exists(id string) bool {
	info, err := os.Stat(f.path(id))
	return err == nil && !info.IsDir()
}

func (f fileStorage) Modified(id string) (time.Time, error) {
	info, err := os.Stat(f.path(id))
	if err != nil {
		return time.Time{}, fmt.Errorf("stat session %s: %w", id, err)
	}
	return info.ModTime(), nil
}

func (f fileStorage) List() ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(f.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		ids = append(ids, filepath.Base(m[:len(m)-len(filepath.Ext(m))]))
	}
	return ids, nil
}

// fazeStorage keeps the record in the shared faze session database under
// sess\x00<id>, with the write time beside it under smt\x00<id>. The
// filesystem's stat has no equivalent in faze, so every write records the
// time the idle sweeper reads back through LastModified.
type fazeStorage struct{}

func (fazeStorage) Load(id string) ([]byte, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return nil, err
	}
	raw, err := db.Get(sessiondb.SessKey(id))
	if errors.Is(err, faze.ErrNotFound) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), raw...), nil
}

func (fazeStorage) Save(id string, data []byte) error {
	return saveFaze(id, data, time.Now())
}

func saveFaze(id string, data []byte, mtime time.Time) error {
	db, err := sessiondb.DB()
	if err != nil {
		return err
	}
	meta := make([]byte, 8)
	binary.BigEndian.PutUint64(meta, uint64(mtime.UnixNano()))
	txn := db.NewTxn()
	txn.Set(sessiondb.SessKey(id), data)
	txn.Set(sessiondb.SessMetaKey(id), meta)
	return txn.Commit()
}

// SessionMeta is the summary a save records beside the session, so a list
// surface can show it without decoding the conversation. It lives under the
// smt\x00 namespace; before summaries existed that key held only the write
// time, eight bytes big-endian, which Modified still accepts.
type SessionMeta struct {
	Title    string `json:"title"`
	Messages int    `json:"messages"`
	Runs     int    `json:"runs"`
	MtimeNS  int64  `json:"mtime_ns"`
}

// summaryWriter is a backend that can store the summary beside the record in
// one write. Backends without it keep the plain save.
type summaryWriter interface {
	SaveWithSummary(id string, data, summary []byte) error
}

// summaryLister is a backend that can return every stored summary without
// loading the sessions themselves.
type summaryLister interface {
	ListSummaries() (map[string][]byte, error)
}

// SessionMetaRecord is one entry of the summary index: the session id, its
// write time, and the summary when the backend holds one. A record that
// predates the index carries no summary, and its caller loads the session.
type SessionMetaRecord struct {
	ID        string
	UpdatedAt time.Time
	Meta      *SessionMeta
}

// sessionMetaOf summarizes a session at save time, when the whole
// conversation is in hand anyway.
func sessionMetaOf(sess *Session) []byte {
	meta := SessionMeta{
		Title:    sess.DisplayTitle(),
		Messages: len(sess.Messages),
		Runs:     len(sess.Runs),
		MtimeNS:  time.Now().UnixNano(),
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil
	}
	return raw
}

// SaveWithSummary writes the record and its summary in one transaction.
func (fazeStorage) SaveWithSummary(id string, data, summary []byte) error {
	if summary == nil {
		return saveFaze(id, data, time.Now())
	}
	db, err := sessiondb.DB()
	if err != nil {
		return err
	}
	txn := db.NewTxn()
	txn.Set(sessiondb.SessKey(id), data)
	txn.Set(sessiondb.SessMetaKey(id), summary)
	return txn.Commit()
}

// ListSummaries returns every stored summary record keyed by session id.
func (fazeStorage) ListSummaries() (map[string][]byte, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return nil, err
	}
	start, end := sessiondb.SessMetaBounds()
	ents, err := db.Scan(start, end)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(ents))
	for _, e := range ents {
		if e.IsTomb() {
			continue
		}
		out[strings.TrimPrefix(string(e.Key), "smt\x00")] = e.Value
	}
	return out, nil
}

// metaTime reads the write time out of a session metadata record: the
// eight-byte big-endian nanoseconds the store wrote before summaries existed,
// or the summary JSON that carries it now.
func metaTime(raw []byte, id string) (time.Time, error) {
	if len(raw) == 8 {
		return time.Unix(0, int64(binary.BigEndian.Uint64(raw))), nil
	}
	var meta SessionMeta
	if err := json.Unmarshal(raw, &meta); err == nil && meta.MtimeNS != 0 {
		return time.Unix(0, meta.MtimeNS), nil
	}
	return time.Time{}, fmt.Errorf("stat session %s: corrupt write time", id)
}

func (fazeStorage) Delete(id string) error {
	db, err := sessiondb.DB()
	if err != nil {
		return err
	}
	for _, key := range [][]byte{sessiondb.SessKey(id), sessiondb.SessMetaKey(id)} {
		if err := db.Delete(key); err != nil && !errors.Is(err, faze.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (fazeStorage) Exists(id string) bool {
	db, err := sessiondb.DB()
	if err != nil {
		return false
	}
	_, err = db.Get(sessiondb.SessKey(id))
	return err == nil
}

func (fazeStorage) Modified(id string) (time.Time, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return time.Time{}, err
	}
	raw, err := db.Get(sessiondb.SessMetaKey(id))
	if errors.Is(err, faze.ErrNotFound) {
		return time.Time{}, fmt.Errorf("stat session %s: %w", id, os.ErrNotExist)
	}
	if err != nil {
		return time.Time{}, err
	}
	return metaTime(raw, id)
}

func (fazeStorage) List() ([]string, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return nil, err
	}
	start, end := sessiondb.SessBounds()
	entries, err := db.Scan(start, end)
	if err != nil {
		return nil, err
	}
	prefix := []byte("sess\x00")
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if len(entry.Key) < len(prefix) {
			continue
		}
		ids = append(ids, string(entry.Key[len(prefix):]))
	}
	sort.Strings(ids)
	return ids, nil
}

// mtimeSetter is faze's ability to record the write time a record carried in
// from the filesystem, so an imported session keeps its original activity
// date for the idle sweeper.
type mtimeSetter interface {
	saveWithMtime(id string, data []byte, mtime time.Time) error
}

func (fazeStorage) saveWithMtime(id string, data []byte, mtime time.Time) error {
	return saveFaze(id, data, mtime)
}

// isSidecarID reports whether id is the record part of a sidecar file name
// (<id>.compacted.json and friends), which stay files beside the sessions.
func isSidecarID(id string) bool {
	for _, suffix := range []string{".compacted", ".todos", ".goal"} {
		if strings.HasSuffix(id, suffix) {
			return true
		}
	}
	return false
}

// importSessionFiles carries the session files left in dir into the faze
// store. It runs on the first open of the faze backend and is idempotent:
// each imported file is renamed to .pre-faze, which both keeps a backup and
// takes it out of every later pass. inbox.json is the Telegram dedup
// journal, not a session, and stays a file untouched.
func importSessionFiles(dir string, st storage) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Get().Warn("sessionstore: read session dir: " + err.Error())
		return
	}
	imported := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || name == "inbox.json" {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if isSidecarID(id) {
			continue
		}
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			logger.Get().Warn("sessionstore: read " + name + ": " + err.Error())
			continue
		}
		// A session record is a JSON object carrying its id; anything else in
		// this directory is not ours to move.
		var probe struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &probe) != nil || probe.ID == "" {
			continue
		}
		if st.Exists(id) {
			// faze already holds this id. Carry the file over only when it
			// is strictly newer than the faze record; otherwise park the
			// copy untouched, so a stale file can never clobber fresher
			// history (the amnesia shape: park beats import).
			info, ierr := entry.Info()
			fzTime, merr := st.Modified(id)
			if ierr != nil || merr != nil || !info.ModTime().After(fzTime) {
				_ = os.Rename(path, path+".pre-faze")
				continue
			}
		}
		var saveErr error
		saved := false
		if ms, ok := st.(mtimeSetter); ok {
			if info, ierr := entry.Info(); ierr == nil {
				saveErr = ms.saveWithMtime(id, raw, info.ModTime())
				saved = saveErr == nil
			}
		}
		if !saved {
			saveErr = st.Save(id, raw)
		}
		if saveErr != nil {
			logger.Get().Warn("sessionstore: import " + name + ": " + saveErr.Error())
			continue
		}
		if rerr := os.Rename(path, path+".pre-faze"); rerr != nil {
			// The record is in faze; a failed rename only leaves the file for
			// the next pass to park.
			logger.Get().Warn("sessionstore: park " + name + ": " + rerr.Error())
			continue
		}
		imported++
	}
	if imported > 0 {
		logger.Get().Info(fmt.Sprintf("sessionstore: imported %d session file(s) into faze", imported))
	}
}
