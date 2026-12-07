package sessionstore

// msglog.go is the faze half of the storage layer, rebuilt around one
// observation from the field: a long session's record is almost entirely its
// messages array (the main chat measured 13.7 MB with 12.7 MB of messages),
// and the record is rewritten whole on every save. Faze keeps every old value
// until compaction collapses it, so the store carried hundreds of
// near-identical copies of the same conversation, which was the bulk of the
// write churn on a busy day.
//
// The fix is two layers:
//
//   - The messages leave the record. Each one sits under its own key,
//     sess-msg\x00<id>\x00<seq>, as its own gzip-compressed JSON record. A
//     save that only appends a turn writes those one or two records and
//     rewrites neither the transcript nor the other messages.
//   - The record itself is compressed with gzip. What is left in it
//     (operations, runs, run events, titles) still rewrites every save, but
//     at a fraction of the bytes.
//
// On load the two are stitched back together: the record, then the log in
// sequence order. Callers see exactly the record they always saw; the split
// lives entirely below the storage interface.
//
// The save path diffs the incoming transcript against the one this process
// last read or wrote (kept in memory per session). Everything before the
// first differing message is untouched; the diff rewrites the log from that
// point on. A fold, which replaces the front of the history with a memory,
// diffs at index zero and rewrites the log whole, which is correct: the
// post-fold transcript is small, and folds are rare. A session that still
// stores messages inside its record (every session written before this
// change) migrates on its next save: the log receives the whole transcript
// once, and every save after that is append-only.
//
// One consequence worth stating plainly: an older binary that loads a
// record in the new format sees a session with no messages, because the
// marker fields mean nothing to it. The transcript itself is intact in the
// log, so re-upgrading restores the full view, but a session saved by an old
// binary in between would drop its marker and strand the log records. Do not
// roll a deployment back past this change with live sessions on the store.

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	faze "ceraa/internal/fazeffi"
	"ceraa/internal/logger"
	"ceraa/internal/sessiondb"
)

// zstdMagic is the frame magic every zstd stream starts with. Records
// written before the gzip switch carry it. Nothing decodes a zstd
// payload in place any more: the boot-time recompression pass
// (RecompressZstdRecords) is the only consumer, and it rewrites the
// frame as gzip on first open.
var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// gzipMagic is the frame magic every gzip stream starts with. New records
// are written gzip, so the prefix doubles as the format marker the same
// way zstdMagic did for the old writer; a payload with neither prefix is
// the raw JSON the very first records were stored as.
var gzipMagic = []byte{0x1f, 0x8b}

// gzipReaderPool holds the gzip readers for the read path. NewReader
// allocates a fresh flate window per payload, and a save re-reads every
// record of the session, so the pool keeps that allocation out of the churn.
var gzipReaderPool = sync.Pool{New: func() any { return &gzipReader{} }}

// gzipReader is a gzip reader built on first use and reset after; Reset
// reuses the flate window instead of allocating a new one.
type gzipReader struct{ z *gzip.Reader }

func (g *gzipReader) reset(r io.Reader) error {
	if g.z == nil {
		z, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		g.z = z
		return nil
	}
	return g.z.Reset(r)
}

// release drops the last payload reference and returns the reader to the pool.
func (g *gzipReader) release() {
	if g.z != nil {
		g.z.Reset(bytes.NewReader(nil))
	}
	gzipReaderPool.Put(g)
}

// gzipWriterPool holds the gzip writers. A gzip writer at BestSpeed is a
// few tens of kilobytes, against the klauspost zstd encoder whose tables
// used to pin megabytes in live heap for the life of the process even at
// the capped window.
var gzipWriterPool = sync.Pool{New: func() any {
	z, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
	return z
}}

// gzipEncode compresses b. A payload too small to benefit is left alone:
// the frame header would cost more than it saves, and the decoder sniffs
// either form.
func gzipEncode(b []byte) []byte {
	if len(b) < 64 {
		return b
	}
	z := gzipWriterPool.Get().(*gzip.Writer)
	defer gzipWriterPool.Put(z)
	var buf bytes.Buffer
	z.Reset(&buf)
	if _, err := z.Write(b); err != nil {
		return b
	}
	if err := z.Close(); err != nil {
		return b
	}
	return buf.Bytes()
}

// decodePayload reverses whatever compression a stored record carries:
// gzip, which new records are written with, or nothing, the raw JSON.
// The legacy zstd form has no read path. The boot-time recompression
// pass rewrites those records as gzip on first open, so a frame seen
// here means the pass did not convert this store.
func decodePayload(b []byte) ([]byte, error) {
	if bytes.HasPrefix(b, zstdMagic) {
		return nil, fmt.Errorf("legacy zstd payload: the boot recompression pass did not convert this record; run once with a build without -tags no_opencode_tls to convert it")
	}
	if !bytes.HasPrefix(b, gzipMagic) {
		return b, nil
	}
	gr := gzipReaderPool.Get().(*gzipReader)
	defer gr.release()
	if err := gr.reset(bytes.NewReader(b)); err != nil {
		return nil, fmt.Errorf("open gzip payload: %w", err)
	}
	// The gzip trailer's last four bytes are ISIZE, the uncompressed
	// length, so the output is allocated once at its final size instead
	// of doubling through io.ReadAll's geometric growth on every record.
	size := 0
	if len(b) >= 4 {
		size = int(binary.LittleEndian.Uint32(b[len(b)-4:]))
	}
	out := make([]byte, size)
	n, err := io.ReadFull(gr.z, out)
	switch err {
	case nil:
		// ISIZE wraps past 4 GiB, so a stream can be longer than the
		// trailer says: read the rest rather than dropping it.
		rest, rerr := io.ReadAll(gr.z)
		if rerr != nil {
			return nil, fmt.Errorf("decode gzip payload: %w", rerr)
		}
		return append(out, rest...), nil
	case io.ErrUnexpectedEOF, io.EOF:
		// A trailer that overstates the payload: keep what was read.
		return out[:n], nil
	default:
		return nil, fmt.Errorf("decode gzip payload: %w", err)
	}
}

// msgLogPrefix is the key namespace the message log lives under. It sorts
// outside the sess\x00 list range (sess-msg vs sess\x00: the dash outranks
// the NUL), so a session listing never sees a message record, and inside it
// the session id keeps one session's messages contiguous.
const msgLogPrefix = "sess-msg\x00"

// msgLogKey builds one message record's key: sess-msg\x00<id>\x00<seq>, the
// sequence eight bytes big-endian so lexicographic key order is sequence
// order.
func msgLogKey(id string, seq int) []byte {
	key := make([]byte, 0, len(msgLogPrefix)+len(id)+9)
	key = append(key, msgLogPrefix...)
	key = append(key, id...)
	key = append(key, 0x00)
	var seqBytes [8]byte
	binary.BigEndian.PutUint64(seqBytes[:], uint64(seq))
	return append(key, seqBytes[:]...)
}

// msgLogBounds returns the scan range covering one session's message log,
// and nothing else: a longer id sharing this prefix sorts past the end.
func msgLogBounds(id string) (start, end []byte) {
	start = append([]byte(msgLogPrefix), id...)
	start = append(start, 0x00)
	end = append(append([]byte(nil), start[:len(start)-1]...), 0x01)
	return start, end
}

// fazeStorage keeps session records in the shared faze session database,
// with each message beside its record in the message log. The zero value is
// ready to use; the cache fills on first use.
//
// The cache holds the transcript this process last read or wrote for each
// session, so a save can diff against what the store actually holds instead
// of re-reading it. A second instance in the same process would hold its own
// cache and simply re-read on its first save of a session; the daemon's
// direct store and its socket server are the two instances in production,
// and the socket path is rare enough that the extra read costs nothing.
type fazeStorage struct {
	mu    sync.Mutex
	cache map[string]logState
	// order tracks cache keys least- to most-recently used, so a daemon that
	// has touched many sessions over its life holds a bounded number of
	// transcripts instead of one per session ever opened.
	order []string
}

// cacheMaxEntries bounds the transcript cache. The cache exists so a save can
// diff against what the store holds; a dropped session simply re-reads its
// transcript on its next save, at the cost of one record read plus one log
// scan.
const cacheMaxEntries = 2

// cacheIdleTTL bounds how long a transcript may sit unused in the cache.
// A session that goes quiet releases its decoded messages after this
// idle age even when it is under the count cap, instead of holding tens
// of megabytes until two newer sessions push it out.
const cacheIdleTTL = 5 * time.Minute

// cachePutLocked stores a transcript and evicts the least recently used
// entries past the cap. The caller holds s.mu.
func (s *fazeStorage) cachePutLocked(key string, st logState) {
	now := time.Now()
	s.evictIdleLocked(now)
	if s.cache == nil {
		s.cache = make(map[string]logState)
	}
	if _, ok := s.cache[key]; !ok {
		s.order = append(s.order, key)
	}
	st.usedAt = now
	s.cache[key] = st
	s.touchLocked(key)
	for len(s.order) > cacheMaxEntries {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.cache, oldest)
	}
}

// touchLocked moves a key to the most-recently-used end. Caller holds s.mu.
func (s *fazeStorage) touchLocked(key string) {
	for i, k := range s.order {
		if k == key {
			copy(s.order[i:], s.order[i+1:])
			s.order[len(s.order)-1] = key
			return
		}
	}
}

func (s *fazeStorage) removeOrderLocked(key string) {
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

// evictIdleLocked drops entries unused for longer than cacheIdleTTL.
// A zero usedAt (an entry stored outside cachePutLocked) is stamped
// rather than evicted, so a sweep never destroys a fresh baseline.
// Caller holds s.mu.
func (s *fazeStorage) evictIdleLocked(now time.Time) {
	for _, key := range append([]string(nil), s.order...) {
		st, ok := s.cache[key]
		if !ok {
			s.removeOrderLocked(key)
			continue
		}
		if st.usedAt.IsZero() {
			st.usedAt = now
			s.cache[key] = st
			continue
		}
		if now.Sub(st.usedAt) > cacheIdleTTL {
			delete(s.cache, key)
			s.removeOrderLocked(key)
		}
	}
}

var fazeRegistry struct {
	mu  sync.Mutex
	set map[*fazeStorage]struct{}
}

var fazeSweeperOnce sync.Once

func registerFazeStorage(s *fazeStorage) {
	fazeRegistry.mu.Lock()
	if fazeRegistry.set == nil {
		fazeRegistry.set = make(map[*fazeStorage]struct{})
	}
	fazeRegistry.set[s] = struct{}{}
	fazeRegistry.mu.Unlock()
	fazeSweeperOnce.Do(func() { go sweepFazeCaches() })
}

func sweepFazeCaches() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for now := range ticker.C {
		fazeRegistry.mu.Lock()
		list := make([]*fazeStorage, 0, len(fazeRegistry.set))
		for s := range fazeRegistry.set {
			list = append(list, s)
		}
		fazeRegistry.mu.Unlock()
		for _, s := range list {
			s.mu.Lock()
			s.evictIdleLocked(now)
			s.mu.Unlock()
		}
	}
}

// cachePut stores a transcript under s.mu.
func (s *fazeStorage) cachePut(key string, st logState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cachePutLocked(key, st)
}

// cacheDrop forgets a session's transcript, if one is held.
func (s *fazeStorage) cacheDrop(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cache, key)
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// logState is one cached transcript: the messages in order, and whether the
// stored form is the message log. A false inLog means the record still
// carries its messages the old way, and its next save migrates them.
type logState struct {
	msgs  []Message
	inLog bool
	// usedAt is the last put or cache hit, the idle-eviction clock.
	usedAt time.Time
	// msgSeq is the message count the record itself carried when this state
	// was read, the check a save validates its cached diff baseline against:
	// a second store instance pointed at the same database moves the log
	// underneath this cache, and only a count that still matches the record
	// says the baseline is the stored one.
	msgSeq int
}

func newFazeStorage() *fazeStorage {
	s := &fazeStorage{cache: make(map[string]logState)}
	registerFazeStorage(s)
	return s
}

// cacheKey namespaces the cache by database directory as well as session id,
// so a test binary that points several stores at several directories never
// lets one directory's transcript answer for another's.
func (s *fazeStorage) cacheKey(id string) string {
	return sessiondb.Dir() + "\x00" + id
}

// storedState reads the transcript as the store currently holds it: the
// record, then the log when the record says the messages live there. It is
// the cache-miss path, and it never writes.
func (s *fazeStorage) storedState(id string) (logState, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return logState{}, err
	}
	raw, err := db.Get(sessiondb.SessKey(id))
	if errors.Is(err, faze.ErrNotFound) {
		return logState{}, nil
	}
	if err != nil {
		return logState{}, err
	}
	plain, err := decodePayload(raw)
	if err != nil {
		return logState{}, fmt.Errorf("decompress session %s: %w", id, err)
	}
	var sess Session
	if err := json.Unmarshal(plain, &sess); err != nil {
		return logState{}, fmt.Errorf("decode session %s: %w", id, err)
	}
	if !sess.MsgLog {
		return logState{msgs: append([]Message(nil), sess.Messages...), inLog: false, msgSeq: len(sess.Messages)}, nil
	}
	msgs, err := s.readLog(db, id, sess.MsgSeq)
	if err != nil {
		return logState{}, err
	}
	msgs = append(append([]Message(nil), sess.Messages...), msgs...)
	return logState{msgs: msgs, inLog: true, msgSeq: len(sess.Messages) + sess.MsgSeq}, nil
}

// storedMsgSeq reads the stored record's message count without decoding the
// transcript. It reports known=false when no record exists, or when the
// record still carries its transcript whole: in that form MsgSeq is not the
// transcript's count, and the caller must fall back to a full storedState
// read rather than trust a count that is not there.
func (s *fazeStorage) storedMsgSeq(id string) (seq int, known bool, err error) {
	db, err := sessiondb.DB()
	if err != nil {
		return 0, false, err
	}
	raw, err := db.Get(sessiondb.SessKey(id))
	if errors.Is(err, faze.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	plain, err := decodePayload(raw)
	if err != nil {
		return 0, false, fmt.Errorf("decompress session %s: %w", id, err)
	}
	var hdr struct {
		MsgSeq int
		MsgLog bool
	}
	if err := json.Unmarshal(plain, &hdr); err != nil {
		return 0, false, fmt.Errorf("decode session %s: %w", id, err)
	}
	if !hdr.MsgLog {
		return 0, false, nil
	}
	return hdr.MsgSeq, true, nil
}

// readLog scans one session's message records in sequence order. seq is the
// count the record believes the log holds; a shortfall means a record went
// missing outside a save, which is logged and worked around rather than
// failing the load, because the transcript that is there is still the truth
// the session can act on.
func (s *fazeStorage) readLog(db *faze.DB, id string, seq int) ([]Message, error) {
	if seq <= 0 {
		return nil, nil
	}
	start, end := msgLogBounds(id)
	ents, err := db.Scan(start, end)
	if err != nil {
		return nil, fmt.Errorf("scan message log for %s: %w", id, err)
	}
	sort.Slice(ents, func(i, j int) bool {
		return bytes.Compare(ents[i].Key, ents[j].Key) < 0
	})
	msgs := make([]Message, 0, seq)
	for _, e := range ents {
		if e.IsTomb() {
			continue
		}
		plain, err := decodePayload(e.Value)
		if err != nil {
			return nil, fmt.Errorf("decompress message record for %s: %w", id, err)
		}
		var m Message
		if err := json.Unmarshal(plain, &m); err != nil {
			return nil, fmt.Errorf("decode message record for %s: %w", id, err)
		}
		msgs = append(msgs, m)
	}
	if len(msgs) != seq {
		logger.Get().Warn(fmt.Sprintf("sessionstore: message log for %s holds %d records, record says %d", id, len(msgs), seq))
	}
	return msgs, nil
}

// Load returns the record bytes as the caller has always seen them: the full
// session, transcript included. The stored form is smaller; this stitches it
// back together, and leaves the cache holding the transcript so the next
// save can diff against it.
func (s *fazeStorage) Load(id string) ([]byte, error) {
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
	plain, err := decodePayload(raw)
	if err != nil {
		return nil, fmt.Errorf("decompress session %s: %w", id, err)
	}
	var sess Session
	if err := json.Unmarshal(plain, &sess); err != nil {
		return nil, fmt.Errorf("decode session %s: %w", id, err)
	}
	var msgs []Message
	inLog := sess.MsgLog
	if inLog {
		if cached := s.cachedMessages(s.cacheKey(id), sess.MsgSeq); cached != nil {
			// The cache holds what this store last read or wrote for the
			// session; when its count matches the record's own marker it is
			// the log, so the per-message decode pass is skipped.
			msgs = cached
		} else {
			logMsgs, err := s.readLog(db, id, sess.MsgSeq)
			if err != nil {
				return nil, err
			}
			msgs = append(append([]Message(nil), sess.Messages...), logMsgs...)
		}
	} else {
		msgs = append([]Message(nil), sess.Messages...)
	}
	s.cachePut(s.cacheKey(id), logState{msgs: append([]Message(nil), msgs...), inLog: inLog, msgSeq: len(msgs)})
	if inLog {
		// The caller's Session unmarshals the returned bytes, so hand it the
		// full transcript with the markers it arrived with: the markers
		// describe the stored form, and the next save judges the diff from
		// this process's cache, not from them.
		sess.Messages = msgs
		out, err := json.Marshal(&sess)
		if err != nil {
			return nil, fmt.Errorf("encode session %s: %w", id, err)
		}
		return out, nil
	}
	return plain, nil
}

// loadSessionDirect returns the decoded session with its transcript stitched
// back together, without the re-marshal/re-unmarshal round-trip the byte
// path pays. The cache keeps the transcript so the next save can diff
// against it.
func (s *fazeStorage) loadSessionDirect(id string) (*Session, error) {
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
	plain, err := decodePayload(raw)
	if err != nil {
		return nil, fmt.Errorf("decompress session %s: %w", id, err)
	}
	var sess Session
	if err := json.Unmarshal(plain, &sess); err != nil {
		return nil, fmt.Errorf("decode session %s: %w", id, err)
	}
	var msgs []Message
	inLog := sess.MsgLog
	if inLog {
		if cached := s.cachedMessages(s.cacheKey(id), sess.MsgSeq); cached != nil {
			// The cache holds what this store last read or wrote for the
			// session; when its count matches the record's own marker it is
			// the log, so the per-message decode pass is skipped.
			msgs = cached
		} else {
			logMsgs, err := s.readLog(db, id, sess.MsgSeq)
			if err != nil {
				return nil, err
			}
			msgs = append(append([]Message(nil), sess.Messages...), logMsgs...)
		}
	} else {
		msgs = append([]Message(nil), sess.Messages...)
	}
	s.cachePut(s.cacheKey(id), logState{msgs: append([]Message(nil), msgs...), inLog: inLog, msgSeq: len(msgs)})
	sess.Messages = msgs
	return &sess, nil
}

// messagesEqual compares two message slices element by element. It runs on
// every save of a long session, so it is plain field comparison rather than
// a re-marshal: comparing the bytes of a 941-message transcript costs a few
// milliseconds of memcmp, which is noise next to the megabytes it saves.
func messagesEqual(a, b []Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !messageEqual(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

func messageEqual(a, b *Message) bool {
	if a.Role != b.Role ||
		a.Content != b.Content ||
		a.ToolCallID != b.ToolCallID ||
		a.ToolName != b.ToolName ||
		a.ToolResult != b.ToolResult ||
		a.ToolResultPresent != b.ToolResultPresent ||
		a.ResultStatus != b.ResultStatus ||
		a.Reasoning != b.Reasoning ||
		a.Compaction != nil != (b.Compaction != nil) {
		return false
	}
	if string(a.ReasoningDetails) != string(b.ReasoningDetails) {
		return false
	}
	if len(a.ToolImages) != len(b.ToolImages) {
		return false
	}
	for i := range a.ToolImages {
		if a.ToolImages[i] != b.ToolImages[i] {
			return false
		}
	}
	if (a.ToolCall == nil) != (b.ToolCall == nil) {
		return false
	}
	if a.ToolCall != nil && *a.ToolCall != *b.ToolCall {
		return false
	}
	if !toolCallsEqual(a.ToolCalls, b.ToolCalls) {
		return false
	}
	if a.Usage != b.Usage || a.Compaction != b.Compaction && !compactionEqual(a.Compaction, b.Compaction) {
		return false
	}
	return true
}

func toolCallsEqual(a, b []ToolCallRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func compactionEqual(a, b *CompactionInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Memory != b.Memory || a.Recent != b.Recent || a.Seq != b.Seq ||
		a.Tier != b.Tier || a.Generation != b.Generation || a.Survived != b.Survived ||
		len(a.Delivered) != len(b.Delivered) {
		return false
	}
	for i := range a.Delivered {
		if a.Delivered[i] != b.Delivered[i] {
			return false
		}
	}
	return true
}

// firstDiff returns the first index where the two transcripts disagree, or
// the shorter length when one is a prefix of the other. Everything before it
// is identical, so a save never needs to touch it.
func firstDiff(next, stored []Message) int {
	n := len(next)
	if len(stored) < n {
		n = len(stored)
	}
	for i := 0; i < n; i++ {
		if !messageEqual(&next[i], &stored[i]) {
			return i
		}
	}
	return n
}

// saveCore is every write path: the caller's marshaled record goes in, the
// messages come out of it into the log, and whatever metadata rides along
// (a memory, an imported write time, or the save time) lands beside the
// record in the same transaction, so a crash mid-save leaves either the old
// session or the new one, never half of each.
//
// The diff is against the cached transcript, or a fresh read of the store
// when this process has not seen the session yet. Migrating a record that
// still carries its messages forces the diff point to zero: those messages
// live in the record being replaced, so every one of them has to reach the
// log before the record lets go of them.
func (s *fazeStorage) saveCore(id string, data, smt []byte) error {
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return fmt.Errorf("decode session %s: %w", id, err)
	}
	return s.saveSessionCore(&sess, smt)
}

// saveSessionCore is the write path for a session the caller already holds
// decoded: no full-session marshal/unmarshal round-trip on the way in. The
// caller's session is never mutated; the stored record is a shallow copy
// with the transcript stripped.
func (s *fazeStorage) saveSessionCore(sess *Session, smt []byte) error {
	id := sess.ID
	db, err := sessiondb.DB()
	if err != nil {
		return err
	}
	next := sess.Messages

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		s.cache = make(map[string]logState)
	}
	key := s.cacheKey(id)
	stored, ok := s.cache[key]
	if ok && stored.inLog {
		// The cache is this store's view, and another writer moves the log
		// underneath it. Diffing against a stale view would clobber the other
		// writer's messages or orphan its tail records, so the cached
		// baseline is checked against the record's own count first: one small
		// header read, and a mismatch costs one full re-read.
		seq, known, seqErr := s.storedMsgSeq(id)
		if seqErr != nil {
			return seqErr
		}
		if !known || seq != stored.msgSeq {
			stored, err = s.storedState(id)
			if err != nil {
				return err
			}
		}
	} else if !ok {
		stored, err = s.storedState(id)
		if err != nil {
			return err
		}
	}

	cut := firstDiff(next, stored.msgs)
	if !stored.inLog {
		// The transcript still lives in the record: the log is empty and
		// every message has to move into it.
		cut = 0
	}
	txn := db.NewTxn()
	if stored.inLog {
		for i := cut; i < len(stored.msgs); i++ {
			txn.Delete(msgLogKey(id, i))
		}
	}
	for i := cut; i < len(next); i++ {
		raw, err := json.Marshal(&next[i])
		if err != nil {
			return fmt.Errorf("encode message %d of %s: %w", i, id, err)
		}
		txn.Set(msgLogKey(id, i), gzipEncode(raw))
	}
	// The record keeps everything except the transcript: the markers tell the
	// loader the messages are in the log, and how many of them to expect.
	count := len(next)
	hdr := *sess
	hdr.Messages = nil
	hdr.MsgLog = true
	hdr.MsgSeq = count
	record, err := json.Marshal(&hdr)
	if err != nil {
		return fmt.Errorf("encode session %s: %w", id, err)
	}
	txn.Set(sessiondb.SessKey(id), gzipEncode(record))
	if smt == nil {
		smt = mtimeBytes(time.Now())
	}
	txn.Set(sessiondb.SessMetaKey(id), smt)
	if err := txn.Commit(); err != nil {
		return err
	}
	s.cachePutLocked(key, logState{msgs: append([]Message(nil), next...), inLog: true, msgSeq: len(next)})
	return nil
}

// mtimeBytes packs a write time the way the pre-memory records carried
// theirs, so an imported session keeps its original activity date.
func mtimeBytes(mtime time.Time) []byte {
	meta := make([]byte, 8)
	binary.BigEndian.PutUint64(meta, uint64(mtime.UnixNano()))
	return meta
}

// Save writes the record and records the save time beside it.
func (s *fazeStorage) Save(id string, data []byte) error {
	return s.saveCore(id, data, nil)
}

// SaveWithMemory writes the record and its memory in one transaction.
func (s *fazeStorage) SaveWithMemory(id string, data, memory []byte) error {
	if memory == nil {
		return s.saveCore(id, data, nil)
	}
	return s.saveCore(id, data, memory)
}

// saveSessionDirect writes a session the caller already holds decoded. The
// memory, when present, rides along in the same transaction.
func (s *fazeStorage) saveSessionDirect(sess *Session, memory []byte) error {
	return s.saveSessionCore(sess, memory)
}

// saveWithMtime carries a write time in from the filesystem on import.
func (s *fazeStorage) saveWithMtime(id string, data []byte, mtime time.Time) error {
	return s.saveCore(id, data, mtimeBytes(mtime))
}

// DeletedStats is the tally the delete path folds a session's final totals
// into before erasing the session: only the stats stay recorded, the context
// itself is deleted as always. The activity board adds this tally to its
// totals, so deleting a session never rewrites its history.
type DeletedStats struct {
	Sessions         int64            `json:"sessions"`
	Runs             int64            `json:"runs,omitempty"`
	ToolCalls        int64            `json:"tool_calls,omitempty"`
	InputTokens      int64            `json:"input_tokens,omitempty"`
	OutputTokens     int64            `json:"output_tokens,omitempty"`
	CacheReadTokens  int64            `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64            `json:"cache_write_tokens,omitempty"`
	SpendUSD         float64          `json:"spend_usd,omitempty"`
	Models           map[string]int64 `json:"models,omitempty"`
	UpdatedAt        time.Time        `json:"updated_at,omitempty"`
}

// mergeDeletedStatsInto decodes the tally's current bytes and adds one
// session's final totals, returning the new encoding. A nil or empty current
// starts a fresh tally.
func mergeDeletedStatsInto(current []byte, add LifetimeStats) ([]byte, error) {
	var tally DeletedStats
	if len(current) > 0 {
		if err := json.Unmarshal(current, &tally); err != nil {
			return nil, fmt.Errorf("decode deleted-stats tally: %w", err)
		}
	}
	tally.Sessions++
	tally.Runs += add.Runs
	tally.ToolCalls += add.ToolCalls
	tally.InputTokens += add.InputTokens
	tally.OutputTokens += add.OutputTokens
	tally.CacheReadTokens += add.CacheReadTokens
	tally.CacheWriteTokens += add.CacheWriteTokens
	tally.SpendUSD += add.SpendUSD
	for model, n := range add.Models {
		if tally.Models == nil {
			tally.Models = map[string]int64{}
		}
		tally.Models[model] += n
	}
	tally.UpdatedAt = time.Now().UTC()
	return json.Marshal(tally)
}

// deletedStatsFor reads a session's record and returns the new deleted-stats
// tally bytes with the session's final totals folded in, or nil when there
// is nothing to fold: no record, an unreadable payload (the legacy zstd form
// has no read path), or an existing tally that cannot be decoded. The delete
// itself must always proceed, so the fold is best-effort and never blocks it.
func deletedStatsFor(db *faze.DB, id string) []byte {
	raw, err := db.Get(sessiondb.SessKey(id))
	if err != nil {
		return nil
	}
	plain, err := decodePayload(raw)
	if err != nil {
		return nil
	}
	var sess Session
	if err := json.Unmarshal(plain, &sess); err != nil {
		return nil
	}
	cur, err := db.Get(sessiondb.DeletedStatsKey())
	if err != nil && !errors.Is(err, faze.ErrNotFound) {
		return nil
	}
	next, err := mergeDeletedStatsInto(cur, sess.FinalTotals())
	if err != nil {
		return nil
	}
	return next
}

// DeletedStats reads the deleted-stats tally. ok is false when nothing has
// been deleted since the tally began.
func DeletedStatsTally() (DeletedStats, bool, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return DeletedStats{}, false, err
	}
	raw, err := db.Get(sessiondb.DeletedStatsKey())
	if errors.Is(err, faze.ErrNotFound) {
		return DeletedStats{}, false, nil
	}
	if err != nil {
		return DeletedStats{}, false, err
	}
	var tally DeletedStats
	if err := json.Unmarshal(raw, &tally); err != nil {
		return DeletedStats{}, false, fmt.Errorf("decode deleted-stats tally: %w", err)
	}
	return tally, true, nil
}

// Delete removes the record, its metadata, and every message record it owns.
// Inside the same transaction the session's final totals first fold into the
// deleted-stats tally, so its stats survive while its context does not.
func (s *fazeStorage) Delete(id string) error {
	db, err := sessiondb.DB()
	if err != nil {
		return err
	}
	txn := db.NewTxn()
	if tally := deletedStatsFor(db, id); tally != nil {
		txn.Set(sessiondb.DeletedStatsKey(), tally)
	}
	txn.Delete(sessiondb.SessKey(id))
	txn.Delete(sessiondb.SessMetaKey(id))
	start, end := msgLogBounds(id)
	txn.DeleteRange(start, end)
	if err := txn.Commit(); err != nil {
		return err
	}
	s.cacheDrop(s.cacheKey(id))
	return nil
}

func (s *fazeStorage) Exists(id string) bool {
	db, err := sessiondb.DB()
	if err != nil {
		return false
	}
	_, err = db.Get(sessiondb.SessKey(id))
	return err == nil
}

func (s *fazeStorage) Modified(id string) (time.Time, error) {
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

func (s *fazeStorage) List() ([]string, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return nil, err
	}
	// Keys only. A scan here materialized every record in the session
	// namespace (the event log decompresses the whole transcript of every
	// session) just to read session ids off the keys, which spiked the heap
	// into the gigabytes whenever a surface listed its sessions.
	start, end := sessiondb.SessBounds()
	keys, err := db.Keys(start, end)
	if err != nil {
		return nil, err
	}
	prefix := []byte("sess\x00")
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		if len(key) < len(prefix) {
			continue
		}
		ids = append(ids, string(key[len(prefix):]))
	}
	sort.Strings(ids)
	return ids, nil
}

// ListMemories returns every stored memory record keyed by session id.
func (s *fazeStorage) ListMemories() (map[string][]byte, error) {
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

// cachedMessages returns the transcript the store cache holds for a session
// when it matches the record's own log markers, or nil when the caller must
// read the log instead. The copy is shallow: strings are immutable and the
// save path already treats decoded message internals as replace-not-edit,
// the same assumption its diff baseline makes.
func (s *fazeStorage) cachedMessages(key string, seq int) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	cached, ok := s.cache[key]
	if !ok || !cached.inLog || len(cached.msgs) != seq {
		return nil
	}
	now := time.Now()
	if !cached.usedAt.IsZero() && now.Sub(cached.usedAt) > cacheIdleTTL {
		delete(s.cache, key)
		s.removeOrderLocked(key)
		return nil
	}
	cached.usedAt = now
	s.cache[key] = cached
	s.touchLocked(key)
	return append([]Message(nil), cached.msgs...)
}

// MigrateSessionLogs moves every record that still carries its whole
// transcript into the message-log form: the messages become per-message log
// records beside the session, and the record keeps only the metadata. A
// record already in the log form is left alone, so the pass is idempotent
// and cheap to repeat at boot. Cold sessions are rarely saved again; without
// this pass their old transcripts sit whole in their records indefinitely,
// paying the full-record decode on every read.
func (s *fazeStorage) MigrateSessionLogs() (int, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return 0, err
	}
	start, end := sessiondb.SessBounds()
	keys, err := db.Keys(start, end)
	if err != nil {
		return 0, fmt.Errorf("list sessions: %w", err)
	}
	prefix := []byte("sess\x00")
	migrated := 0
	for _, key := range keys {
		if len(key) <= len(prefix) {
			continue
		}
		id := string(key[len(prefix):])
		raw, err := db.Get(sessiondb.SessKey(id))
		if err != nil {
			return migrated, fmt.Errorf("read session %s: %w", id, err)
		}
		plain, err := decodePayload(raw)
		if err != nil {
			return migrated, fmt.Errorf("decompress session %s: %w", id, err)
		}
		var sess Session
		if err := json.Unmarshal(plain, &sess); err != nil {
			return migrated, fmt.Errorf("decode session %s: %w", id, err)
		}
		if sess.MsgLog || len(sess.Messages) == 0 {
			continue
		}
		txn := db.NewTxn()
		// Anything already sitting in the log past the transcript's length is
		// residue from an interrupted write; the migrated log is authoritative
		// exactly to the record's length, so the surplus goes.
		logStart, logEnd := msgLogBounds(id)
		if ents, serr := db.Scan(logStart, logEnd); serr == nil {
			for _, e := range ents {
				if e.IsTomb() || len(e.Key) < 8 {
					continue
				}
				seq := binary.BigEndian.Uint64(e.Key[len(e.Key)-8:])
				if int(seq) >= len(sess.Messages) {
					txn.Delete(e.Key)
				}
			}
		}
		for i := range sess.Messages {
			mraw, err := json.Marshal(&sess.Messages[i])
			if err != nil {
				return migrated, fmt.Errorf("encode message %d of %s: %w", i, id, err)
			}
			txn.Set(msgLogKey(id, i), gzipEncode(mraw))
		}
		hdr := sess
		hdr.Messages = nil
		hdr.MsgLog = true
		hdr.MsgSeq = len(sess.Messages)
		hraw, err := json.Marshal(&hdr)
		if err != nil {
			return migrated, fmt.Errorf("encode session %s: %w", id, err)
		}
		txn.Set(sessiondb.SessKey(id), gzipEncode(hraw))
		if err := txn.Commit(); err != nil {
			return migrated, fmt.Errorf("commit migration of %s: %w", id, err)
		}
		s.cacheDrop(s.cacheKey(id))
		migrated++
	}
	return migrated, nil
}

// RecompressZstdRecords rewrites every stored payload still in the legacy
// zstd form as gzip. It runs once at open, before the message-log and
// memory-key passes, and is the only reader of the legacy zstd form: the read path is gone
// (decodePayload refuses a frame), so a store this pass has covered holds
// nothing a later read cannot decode. A build tagged no_opencode_tls
// carries no zstd code and cannot convert here; records stay untouched
// with a warning each. A record the pass cannot read is skipped, not
// failed: the pass never destroys data it cannot parse.
func (s *fazeStorage) RecompressZstdRecords() (int, error) {
	db, err := sessiondb.DB()
	if err != nil {
		return 0, err
	}
	sessStart, sessEnd := sessiondb.SessBounds()
	msgStart := []byte(msgLogPrefix)
	msgEnd := append(append([]byte{}, msgStart...), 0xff, 0xff, 0xff, 0xff)
	converted := 0
	for _, bounds := range [][2][]byte{{sessStart, sessEnd}, {msgStart, msgEnd}} {
		keys, err := db.Keys(bounds[0], bounds[1])
		if err != nil {
			return converted, fmt.Errorf("list records under %q: %w", bounds[0], err)
		}
		txn := db.NewTxn()
		pending := 0
		for _, key := range keys {
			raw, err := db.Get(key)
			if err != nil || !bytes.HasPrefix(raw, zstdMagic) {
				continue
			}
			plain, err := zstdDecode(raw)
			if err != nil {
				logger.Get().Warn("sessionstore: skipping unreadable legacy record: " + err.Error())
				continue
			}
			txn.Set(key, gzipEncode(plain))
			pending++
			converted++
			if pending >= 200 {
				if err := txn.Commit(); err != nil {
					return converted, fmt.Errorf("commit recompression batch: %w", err)
				}
				txn = db.NewTxn()
				pending = 0
			}
		}
		if pending > 0 {
			if err := txn.Commit(); err != nil {
				return converted, fmt.Errorf("commit recompression batch: %w", err)
			}
		}
	}
	return converted, nil
}

// DocGet answers a document read for a socket client that cannot open the
// faze database while this process holds it. The freshness rule is the one
// DocLoad applies directly: the stored document wins unless the legacy file
// is strictly newer, in which case the file is imported first.
func (s *fazeStorage) DocGet(name, legacyPath string) ([]byte, bool, error) {
	return sessiondb.DocLoad(name, legacyPath)
}

// DocPut stores a document for a socket client.
func (s *fazeStorage) DocPut(name string, data []byte) error {
	return sessiondb.DocPut(name, data)
}

// DocDelete removes a document for a socket client.
func (s *fazeStorage) DocDelete(name string) error {
	return sessiondb.DocDelete(name)
}
