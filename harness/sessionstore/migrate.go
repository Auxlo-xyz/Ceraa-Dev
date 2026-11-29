package sessionstore

import (
	"bytes"
	"fmt"

	"ceraa/internal/sessiondb"
)

// The summary-to-memory key rename renamed the JSON keys the storage layer
// writes, which would have left every record already on the volume unreadable
// by the new names. Two pieces close that gap: the decode side (custom
// unmarshalers on the three structs) accepts the old key forever, and the
// rewrite side, in this file, converges stored records on the new key so the
// old spelling stops living on disk.

const (
	summaryKeyLegacy  = `"summary":`
	summaryKeyCurrent = `"memory":`
)

// RenameSummaryKey rewrites a stored blob from the legacy "summary" JSON key
// to the "memory" one, byte-exact: nothing is decoded or re-encoded, so no
// field the current structs have retired can drop out of the record. Only
// unescaped occurrences are rewritten. A quote inside a JSON string value is
// always escaped, so content that merely mentions the word (an agent
// discussing this very key, say) survives untouched. Returns the blob and
// whether it changed.
func RenameSummaryKey(raw []byte) ([]byte, bool) {
	if !bytes.Contains(raw, []byte(summaryKeyLegacy)) {
		return raw, false
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); {
		j := bytes.Index(raw[i:], []byte(summaryKeyLegacy))
		if j < 0 {
			out = append(out, raw[i:]...)
			break
		}
		at := i + j
		if at > 0 && raw[at-1] == '\\' {
			// Escaped inside a string value: content, not a key. Keep the
			// backslash and the quote, resume scanning after the quote.
			out = append(out, raw[i:at+1]...)
			i = at + 1
			continue
		}
		out = append(out, raw[i:at]...)
		out = append(out, summaryKeyCurrent...)
		i = at + len(summaryKeyLegacy)
	}
	return out, true
}

// migrateMemoryKeys rewrites the stored records that still carry the legacy
// "summary" key: the session records themselves (compaction checkpoints and
// attempts ride inside them) and the per-message records of the message log.
// It runs inside the process that holds the faze database, at open, before
// anything reads the records. Records already under the new key are left
// alone, so like the legacy-record migration this is cheap to repeat on
// every boot.
func (s *fazeStorage) migrateMemoryKeys() (int, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return 0, err
	}
	n := 0

	// Session records: sess\x00<id>.
	start, end := sessiondb.SessBounds()
	ents, err := db.Scan(start, end)
	if err != nil {
		return n, fmt.Errorf("scan session records: %w", err)
	}
	txn := db.NewTxn()
	for _, e := range ents {
		if e.IsTomb() {
			continue
		}
		plain, err := decodePayload(e.Value)
		if err != nil {
			return n, fmt.Errorf("decompress session record: %w", err)
		}
		out, changed := RenameSummaryKey(plain)
		if !changed {
			continue
		}
		txn.Set(e.Key, gzipEncode(out))
		n++
	}
	if n > 0 {
		if err := txn.Commit(); err != nil {
			return 0, fmt.Errorf("rewrite session records: %w", err)
		}
	}

	// Message-log records: sess-msg\x00<id>\x00<seq>. The namespace sorts
	// outside the sess\x00 range, so this is a second scan, over the prefix
	// plus the widest key the ids can grow into. Session ids are text, so no
	// record key begins with a raw 0xff byte and the bound holds.
	start = append([]byte(nil), msgLogPrefix...)
	end = append(append([]byte(nil), msgLogPrefix...), 0xff, 0xff, 0xff)
	ents, err = db.Scan(start, end)
	if err != nil {
		return n, fmt.Errorf("scan message log: %w", err)
	}
	txn = db.NewTxn()
	changed := 0
	for _, e := range ents {
		if e.IsTomb() {
			continue
		}
		plain, err := decodePayload(e.Value)
		if err != nil {
			return n, fmt.Errorf("decompress message record: %w", err)
		}
		out, ok := RenameSummaryKey(plain)
		if !ok {
			continue
		}
		txn.Set(e.Key, gzipEncode(out))
		changed++
	}
	if changed > 0 {
		if err := txn.Commit(); err != nil {
			return n, fmt.Errorf("rewrite message records: %w", err)
		}
		n += changed
	}
	return n, nil
}

// MigrateMemoryKeys rewrites every stored record that still uses the legacy
// "summary" JSON key, for a caller that holds the database itself: the
// memigrate subcommand. The daemon runs the same pass when it opens the
// store, so this only matters for a store no process has booted since the
// rename, and it fails when another process holds the database: run it while
// the bot is stopped.
func MigrateMemoryKeys() (int, error) {
	return newFazeStorage().migrateMemoryKeys()
}
