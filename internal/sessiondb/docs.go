package sessiondb

// docs.go holds Ceraa's runtime JSON documents: the Telegram dedup journal,
// the compiled instruction cache, goal plans, compaction archives and the
// evaluation store. Each used to be its own file beside the sessions or under
// the data dir; they all live in the faze database now, keyed under
// doc\x00<name>, so no Ceraa store writes JSON state files any more.
//
// The write time rides beside each document under dmt\x00<name>, the same
// shape the session records use, so a legacy file that is strictly newer than
// the stored document can still win its one-time import instead of a stale
// copy clobbering fresher state.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	faze "ceraa/internal/fazeffi"
)

// ErrDocsDisabled is returned by the document helpers when the document store
// is switched off. Tests set it, so the stores keep their historical on-disk
// behavior unless a test deliberately exercises the faze path.
var ErrDocsDisabled = errors.New("document store disabled")

var docsDisabled atomic.Bool

// DisableDocs turns the document store off for this process. Tests call it.
func DisableDocs() { docsDisabled.Store(true) }

// EnableDocs reverses DisableDocs, for tests that deliberately exercise the
// faze path.
func EnableDocs() { docsDisabled.Store(false) }

// DocName namespaces a document under base, keyed by the store's own
// identity (its legacy file path or directory), so two stores pointed at
// different directories never share a document and tests stay isolated.
func DocName(base, identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return base + "/" + hex.EncodeToString(sum[:4])
}

func docKey(name string) []byte     { return append([]byte("doc\x00"), name...) }
func docMetaKey(name string) []byte { return append([]byte("dmt\x00"), name...) }

// DocGet returns the document bytes stored under name.
func DocGet(name string) ([]byte, bool, error) {
	if docsDisabled.Load() {
		return nil, false, ErrDocsDisabled
	}
	db, err := DB()
	if err != nil {
		// Second process beside a live daemon: the engine refuses the
		// live WAL, so the daemon answers over its socket instead.
		return docViaSocket("doc-get", name, "", nil)
	}
	raw, err := db.Get(docKey(name))
	if errors.Is(err, faze.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	// fazeffi.Get copies the value out of its scratch buffer, so raw is
	// already an owned slice: no second copy here.
	return raw, true, nil
}

// DocMtime returns the write time recorded for the document.
func DocMtime(name string) (time.Time, error) {
	if docsDisabled.Load() {
		return time.Time{}, ErrDocsDisabled
	}
	db, err := DB()
	if err != nil {
		return time.Time{}, err
	}
	raw, err := db.Get(docMetaKey(name))
	if errors.Is(err, faze.ErrNotFound) {
		return time.Time{}, fmt.Errorf("doc %s: %w", name, os.ErrNotExist)
	}
	if err != nil {
		return time.Time{}, err
	}
	if len(raw) != 8 {
		return time.Time{}, fmt.Errorf("doc %s: corrupt write time", name)
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(raw))), nil
}

// DocPut stores the document bytes and their write time durably.
func DocPut(name string, raw []byte) error {
	return DocPutAt(name, raw, time.Now())
}

// DocPutAt stores the document bytes with an explicit write time, so an
// import can carry the legacy file's own mtime instead of "now".
func DocPutAt(name string, raw []byte, at time.Time) error {
	if docsDisabled.Load() {
		return ErrDocsDisabled
	}
	db, err := DB()
	if err != nil {
		_, _, serr := docViaSocket("doc-put", name, "", raw)
		return serr
	}
	meta := make([]byte, 8)
	binary.BigEndian.PutUint64(meta, uint64(at.UnixNano()))
	txn := db.NewTxn()
	txn.Set(docKey(name), raw)
	txn.Set(docMetaKey(name), meta)
	return txn.Commit()
}

// DocDelete removes a document and its write time.
func DocDelete(name string) error {
	if docsDisabled.Load() {
		return ErrDocsDisabled
	}
	db, err := DB()
	if err != nil {
		_, _, serr := docViaSocket("doc-delete", name, "", nil)
		return serr
	}
	for _, key := range [][]byte{docKey(name), docMetaKey(name)} {
		if err := db.Delete(key); err != nil && !errors.Is(err, faze.ErrNotFound) {
			return err
		}
	}
	return nil
}

// DocLoad reads the document under name, falling back to the legacy file at
// path when faze does not hold it yet. A file that reads back is imported
// into faze; once the stored bytes verify identical to the file's, the file
// is removed, so the import leaves no JSON behind. A stored document wins
// over the file unless the file is strictly newer, in which case the file is
// imported and the document replaced — the same freshness rule the session
// import follows, so a stale copy can never clobber fresher state.
func DocLoad(name, legacyPath string) ([]byte, bool, error) {
	if _, err := DB(); err != nil && !docsDisabled.Load() {
		// Live daemon holds the WAL: its doc-get runs this same
		// freshness rule daemon-side and returns the winning bytes.
		if raw, ok, serr := docViaSocket("doc-get", name, legacyPath, nil); serr == nil {
			return raw, ok, nil
		}
	}
	doc, ok, derr := DocGet(name)
	if derr == nil && ok {
		docAt, merr := DocMtime(name)
		info, serr := os.Stat(legacyPath)
		switch {
		case serr != nil:
			// No file beside the document; the document is the whole story.
		case merr == nil && info.ModTime().After(docAt):
			// The file is strictly newer than the document: import it.
			fb, ferr := os.ReadFile(legacyPath)
			if ferr == nil {
				if perr := DocPutAt(name, fb, info.ModTime()); perr == nil {
					if back, bok, gerr := DocGet(name); gerr == nil && bok && bytes.Equal(back, fb) {
						_ = os.Remove(legacyPath)
						return fb, true, nil
					}
				}
				return fb, true, nil
			}
		default:
			// The document is at least as fresh as the file: the file is a
			// leftover import source. Park it for the cleanup pass rather
			// than deleting data nobody has compared byte for byte.
			_ = os.Rename(legacyPath, legacyPath+".pre-faze")
		}
		return doc, true, nil
	}
	// No document yet, or the database is not reachable from here.
	fb, ferr := os.ReadFile(legacyPath)
	if ferr != nil {
		if derr != nil && !errors.Is(derr, ErrDocsDisabled) {
			return nil, false, derr
		}
		return nil, false, nil
	}
	if derr == nil {
		// Database reachable, document absent: import the file once, and
		// drop it only after the stored bytes read back identical.
		if perr := DocPutAt(name, fb, fileModTime(legacyPath)); perr == nil {
			if back, bok, gerr := DocGet(name); gerr == nil && bok && bytes.Equal(back, fb) {
				_ = os.Remove(legacyPath)
			}
		}
	}
	return fb, true, nil
}

// DocStamps returns each document's write time under base with the given
// identity in one metadata range scan, instead of a Get per document. Callers
// that only need to know what changed pay one range call, not one round trip
// per document.
func DocStamps(base, identity string) (map[string]time.Time, error) {
	if docsDisabled.Load() {
		return nil, ErrDocsDisabled
	}
	db, err := DB()
	if err != nil {
		return nil, err
	}
	prefix := docMetaKey(DocName(base, identity) + "/")
	start := prefix
	end := append([]byte(nil), start...)
	end[len(end)-1]++
	entries, err := db.Scan(start, end)
	if err != nil {
		return nil, err
	}
	stamps := make(map[string]time.Time, len(entries))
	for _, entry := range entries {
		id, ok := strings.CutPrefix(string(entry.Key), string(prefix))
		if !ok || len(entry.Value) != 8 {
			continue
		}
		stamps[id] = time.Unix(0, int64(binary.BigEndian.Uint64(entry.Value)))
	}
	return stamps, nil
}

func fileModTime(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Now()
}

// DocList returns the ids of the documents stored under base with the given
// identity. It scans the document namespace and filters by prefix, which
// stays cheap because the namespace holds one key per runtime document.
func DocList(base, identity string) ([]string, error) {
	if docsDisabled.Load() {
		return nil, ErrDocsDisabled
	}
	db, err := DB()
	if err != nil {
		return nil, err
	}
	prefix := DocName(base, identity) + "/"
	start := docKey("")
	end := append([]byte(nil), start...)
	end[len(end)-1]++
	keys, err := db.Keys(start, end)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, key := range keys {
		name := string(bytes.TrimPrefix(key, docKey("")))
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			ids = append(ids, rest)
		}
	}
	return ids, nil
}
