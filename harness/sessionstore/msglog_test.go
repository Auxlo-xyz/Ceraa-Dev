package sessionstore

import (
	"encoding/json"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/internal/sessiondb"
)

// msglog_test.go exercises the message log directly: the count of records
// under sess-msg is the observable the design is about, so the tests read it
// rather than inferring from load alone.

func msglogSave(t *testing.T, store *fazeStorage, id string, msgs []Message) {
	t.Helper()
	sess := &Session{ID: id, Version: schemaVersion, Messages: msgs}
	raw, err := json.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(id, raw); err != nil {
		t.Fatal(err)
	}
}

func msglogLoad(t *testing.T, store *fazeStorage, id string) *Session {
	t.Helper()
	raw, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatal(err)
	}
	return &sess
}

func msglogCount(t *testing.T, id string) int {
	t.Helper()
	db, err := sessiondb.DB()
	if err != nil {
		t.Fatal(err)
	}
	start, end := msgLogBounds(id)
	ents, err := db.Scan(start, end)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if !e.IsTomb() {
			n++
		}
	}
	return n
}

func msglogMsgs(n int) []Message {
	out := make([]Message, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Message{Role: llm.RoleUser, Content: "message " + string(rune('a'+i))})
	}
	return out
}

// TestMsgLogAppendOnly is the behaviour the log exists for: a save that
// appends a turn writes only the new messages, and a save that changes
// nothing writes none.
func TestMsgLogAppendOnly(t *testing.T) {
	store := newFazeStorage()
	const id = "msglog-append"
	msglogSave(t, store, id, msglogMsgs(2))
	if got := msglogLoad(t, store, id); len(got.Messages) != 2 {
		t.Fatalf("first save should load 2 messages, got %d", len(got.Messages))
	}
	msglogSave(t, store, id, msglogMsgs(4))
	if got := msglogLoad(t, store, id); len(got.Messages) != 4 {
		t.Fatalf("append should load 4 messages, got %d", len(got.Messages))
	}
	if n := msglogCount(t, id); n != 4 {
		t.Fatalf("log should hold exactly 4 records, got %d", n)
	}
	// A no-change save rewrites the record's other fields without touching
	// the log.
	msglogSave(t, store, id, msglogMsgs(4))
	if got := msglogLoad(t, store, id); len(got.Messages) != 4 {
		t.Fatalf("no-change save should load 4 messages, got %d", len(got.Messages))
	}
	if n := msglogCount(t, id); n != 4 {
		t.Fatalf("no-change save must not add records, got %d", n)
	}
}

// TestMsgLogLegacyMigration: a record written before the log carries its
// messages inside itself; its first save moves all of them into the log and
// the record stops carrying any.
func TestMsgLogLegacyMigration(t *testing.T) {
	store := newFazeStorage()
	const id = "msglog-legacy"
	// A legacy record: messages inside, no marker.
	raw, err := json.Marshal(&Session{ID: id, Version: 3, Messages: msglogMsgs(3)})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(id, raw); err != nil {
		t.Fatal(err)
	}
	if got := msglogLoad(t, store, id); len(got.Messages) != 3 {
		t.Fatalf("legacy record should load 3 messages, got %d", len(got.Messages))
	}
	// The save that migrates also carries the new turn.
	msglogSave(t, store, id, msglogMsgs(4))
	if got := msglogLoad(t, store, id); len(got.Messages) != 4 {
		t.Fatalf("migrated session should load 4 messages, got %d", len(got.Messages))
	}
	if n := msglogCount(t, id); n != 4 {
		t.Fatalf("migration should put every message in the log, got %d records", n)
	}
}

// TestMsgLogFold: a fold replaces the front of the history with a memory,
// so the diff starts at zero: the old log records are tombstoned and the
// post-fold transcript is what the log holds.
func TestMsgLogFold(t *testing.T) {
	store := newFazeStorage()
	const id = "msglog-fold"
	msglogSave(t, store, id, msglogMsgs(4))
	folded := []Message{
		{Role: llm.RoleUser, Content: "memory of everything before"},
		{Role: llm.RoleUser, Content: "message d"},
	}
	msglogSave(t, store, id, folded)
	if got := msglogLoad(t, store, id); len(got.Messages) != 2 {
		t.Fatalf("folded session should load 2 messages, got %d", len(got.Messages))
	}
	if n := msglogCount(t, id); n != 2 {
		t.Fatalf("fold should leave 2 log records, got %d", n)
	}
}

// TestMsgLogTailReplace: a message near the tail changed in place, and the
// save rewrites only from the first difference.
func TestMsgLogTailReplace(t *testing.T) {
	store := newFazeStorage()
	const id = "msglog-tail"
	msglogSave(t, store, id, msglogMsgs(4))
	edited := msglogMsgs(4)
	edited[3].Content = "message d, edited"
	msglogSave(t, store, id, edited)
	got := msglogLoad(t, store, id)
	if got.Messages[3].Content != "message d, edited" {
		t.Fatalf("edited message did not persist: %q", got.Messages[3].Content)
	}
	if n := msglogCount(t, id); n != 4 {
		t.Fatalf("tail replace should leave 4 records, got %d", n)
	}
}

// TestMsgLogDeleteCleans: deleting a session takes its message records with
// it, or the log would leak one session's transcript into the store forever.
func TestMsgLogDeleteCleans(t *testing.T) {
	store := newFazeStorage()
	const id = "msglog-delete"
	msglogSave(t, store, id, msglogMsgs(3))
	if err := store.Delete(id); err != nil {
		t.Fatal(err)
	}
	if n := msglogCount(t, id); n != 0 {
		t.Fatalf("delete should clear the log, got %d records", n)
	}
}

// TestPayloadRoundTrip: gzip payloads decode to what went in, the legacy
// zstd form is refused by name, and raw payloads pass through untouched.
func TestPayloadRoundTrip(t *testing.T) {
	raw := []byte(`{"role":"user","content":"hello"}`)
	got, err := decodePayload(gzipEncode(raw))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(raw) {
		t.Fatalf("gzip round trip mismatch: %q", got)
	}
	if _, err := decodePayload(append(append([]byte(nil), zstdMagic...), raw...)); err == nil || !strings.Contains(err.Error(), "legacy zstd payload") {
		t.Fatalf("legacy zstd payload should be refused now, got %v", err)
	}
	passthrough, err := decodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(passthrough) != string(raw) {
		t.Fatalf("raw payload should pass through: %q", passthrough)
	}
}

// TestMsgLogMemoryBesideRecord: the memory index keeps working on top of
// the log, and Modified reads the memory's write time.
func TestMsgLogMemoryBesideRecord(t *testing.T) {
	store := newFazeStorage()
	const id = "msglog-memory"
	sess := &Session{ID: id, Version: schemaVersion, Messages: msglogMsgs(2), Title: "memory check"}
	data, err := json.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	memory := sessionMetaOf(sess)
	if err := store.SaveWithMemory(id, data, memory); err != nil {
		t.Fatal(err)
	}
	memories, err := store.ListMemories()
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := memories[id]
	if !ok {
		t.Fatalf("memory missing from index: %v", memories)
	}
	var meta SessionMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Messages != 2 || meta.Title != "memory check" {
		t.Fatalf("memory carried wrong counts: %+v", meta)
	}
	if _, err := store.Modified(id); err != nil {
		t.Fatalf("Modified on a folded session: %v", err)
	}
}

// A second store instance pointed at the same database moves the log
// underneath the first store's cache. The next save must check the record's
// own message count before trusting the cached diff baseline, or the two
// writers clobber and orphan each other's records.
func TestMsgLogSaveValidatesTheCacheAgainstTheStoredCount(t *testing.T) {
	storeA := newFazeStorage()
	msglogSave(t, storeA, "drift", msglogMsgs(3))
	storeB := newFazeStorage()
	other := make([]Message, 5)
	for i := range other {
		other[i] = Message{Role: llm.RoleUser, Content: "stale " + string(rune('0'+i))}
	}
	msglogSave(t, storeB, "drift", other)
	// storeA's cache still holds its own three-message view of the log.
	msglogSave(t, storeA, "drift", msglogMsgs(4))
	sess := msglogLoad(t, newFazeStorage(), "drift")
	if len(sess.Messages) != 4 {
		t.Fatalf("messages = %d, want the four storeA saved", len(sess.Messages))
	}
	for i, m := range sess.Messages {
		if want := "message " + string(rune('a'+i)); m.Content != want {
			t.Errorf("message %d = %q, want %q", i, m.Content, want)
		}
	}
	if n := msglogCount(t, "drift"); n != 4 {
		t.Errorf("log holds %d records, want 4 with none of the other writer's left over", n)
	}
}
