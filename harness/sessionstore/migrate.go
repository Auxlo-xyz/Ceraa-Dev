package sessionstore

import (
	"bytes"
	"encoding/json"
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
// to the "memory" one, byte-exact outside the renamed key tokens: nothing is
// decoded or re-encoded, so no field the current structs have retired can
// drop out of the record.
//
// Only the three storage shapes that owned the rename are rewritten: a
// compaction checkpoint's summary, an attempt's summary, and a memory
// entry's summary. Every other "summary" key is somebody else's field and
// must survive untouched, above all the injected tool-summary property
// inside a frozen tool_window declaration: renaming that one exposed a
// "memory" field in the shell schema while the tool gate still required
// "summary", and because the pass runs at every boot it re-corrupted the
// declaration after every save. String content is never rewritten either:
// the scanner tracks JSON structure, so a mention inside a message is a
// value, not a key. An unparseable blob is returned unchanged; the decode
// side accepts the legacy key regardless.
func RenameSummaryKey(raw []byte) ([]byte, bool) {
	if !bytes.Contains(raw, []byte(`"summary"`)) {
		return raw, false
	}
	spans, ok := legacySummaryKeySpans(raw)
	if !ok || len(spans) == 0 {
		return raw, false
	}
	out := make([]byte, 0, len(raw))
	at := 0
	for _, span := range spans {
		out = append(out, raw[at:span[0]]...)
		out = append(out, `"memory"`...)
		at = span[1]
	}
	out = append(out, raw[at:]...)
	return out, true
}

// legacySummaryKeySpans returns the byte spans of the "summary" key tokens
// that belong to the storage rename, by walking the JSON structure and
// remembering how each object was reached: through a "compaction" key, or
// as an element of an "attempts" or "entries" array.
func legacySummaryKeySpans(raw []byte) ([][2]int, bool) {
	type frame struct {
		object     bool
		viaKey     string // object key whose value this container is
		parentList string // array key this container is an element of
		key        string // pending key inside an object frame
		expectKey  bool
	}
	var spans [][2]int
	var stack []frame
	// pendingVia is the key the next container value sits under, and
	// pendingList the array key it is an element of.
	pendingVia, pendingList := "", ""
	i := 0
	for i < len(raw) {
		switch c := raw[i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ':' || c == ',':
			i++
		case c == '{' || c == '[':
			via, list := pendingVia, pendingList
			if len(stack) > 0 && !stack[len(stack)-1].object {
				// An element of an array: the list it sits in is the
				// key the array itself sits under, for every element,
				// not just the first.
				via, list = "", stack[len(stack)-1].viaKey
			}
			stack = append(stack, frame{object: c == '{', viaKey: via, parentList: list, expectKey: c == '{'})
			pendingVia, pendingList = "", ""
			i++
		case c == '}' || c == ']':
			if len(stack) == 0 {
				return nil, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) > 0 && stack[len(stack)-1].object {
				// The container was a value in the parent object, so
				// the parent expects its next key.
				stack[len(stack)-1].expectKey = true
			}
			i++
		case c == '"':
			end := i + 1
			for end < len(raw) {
				if raw[end] == '\\' {
					end += 2
					continue
				}
				if raw[end] == '"' {
					break
				}
				end++
			}
			if end >= len(raw) {
				return nil, false
			}
			end++ // closing quote
			var text string
			if err := json.Unmarshal(raw[i:end], &text); err != nil {
				return nil, false
			}
			if len(stack) > 0 && stack[len(stack)-1].object && stack[len(stack)-1].expectKey {
				top := &stack[len(stack)-1]
				top.key = text
				top.expectKey = false
				if text == "summary" && (top.viaKey == "compaction" || top.parentList == "attempts" || top.parentList == "entries") {
					spans = append(spans, [2]int{i, end})
				}
				pendingVia = text
				if top.parentList != "" {
					// A container under this key is not an element of
					// the list the object itself sits in.
					pendingList = ""
				}
			} else {
				// A string value: the next container is an array element
				// only when this value's slot is one, which the bracket
				// handling below re-derives; clear the pending key.
				pendingVia, pendingList = "", ""
				if len(stack) > 0 && stack[len(stack)-1].object {
					stack[len(stack)-1].expectKey = true
				}
			}
			i = end
		default:
			// Number, true, false, null: consume to the next delimiter.
			for i < len(raw) && !bytes.ContainsRune([]byte(" \t\n\r,}]"), rune(raw[i])) {
				i++
			}
			pendingVia, pendingList = "", ""
			if len(stack) > 0 && stack[len(stack)-1].object {
				stack[len(stack)-1].expectKey = true
			}
		}
	}
	if len(stack) != 0 {
		return nil, false
	}
	return spans, true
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
