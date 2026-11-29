//go:build !no_opencode_tls

package sessionstore

import (
	"encoding/json"
	"testing"

	"ceraa/harness/llm"
	"ceraa/internal/sessiondb"
)

// The migration pass converts records that still carry their whole transcript
// into the message-log form, so a cold session never pays the full-record
// decode again. These tests pin the conversion, its idempotence, the cleanup
// of log residue past the transcript, and the warm-cache load that skips the
// per-message decode on a read.

func writeLegacyRecord(t *testing.T, id string, msgs []Message) {
	t.Helper()
	db, err := sessiondb.DB()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(&Session{ID: id, Version: 3, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	txn := db.NewTxn()
	txn.Set(sessiondb.SessKey(id), zstdEncode(raw))
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
}

func readStoredHeader(t *testing.T, id string) Session {
	t.Helper()
	db, err := sessiondb.DB()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := db.Get(sessiondb.SessKey(id))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := decodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	if err := json.Unmarshal(plain, &sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

func legacyMessages() []Message {
	return []Message{
		{Role: llm.RoleUser, Content: "one"},
		{Role: llm.RoleAssistant, Content: "two"},
		{Role: llm.RoleUser, Content: "three"},
	}
}

func messagesMatch(t *testing.T, got []Message) {
	t.Helper()
	want := legacyMessages()
	if len(got) != len(want) {
		t.Fatalf("loaded %d messages, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Role != want[i].Role || got[i].Content != want[i].Content {
			t.Fatalf("message %d changed: %q/%q, want %q/%q", i, got[i].Role, got[i].Content, want[i].Role, want[i].Content)
		}
	}
}

func TestMigrateSessionLogsConvertsLegacyRecords(t *testing.T) {
	// The migration and the cache run on the faze storage: the file layout
	// has no message log to convert into, so these tests drive the
	// production backend.
	store := &Store{dir: t.TempDir(), st: newFazeStorage()}
	writeLegacyRecord(t, "migrate-conv", legacyMessages())

	if _, err := store.MigrateSessionLogs(); err != nil {
		t.Fatal(err)
	}
	hdr := readStoredHeader(t, "migrate-conv")
	if !hdr.MsgLog || hdr.MsgSeq != 3 || hdr.Messages != nil {
		t.Fatalf("header after migration: MsgLog=%v MsgSeq=%d len(Messages)=%d", hdr.MsgLog, hdr.MsgSeq, len(hdr.Messages))
	}
	loaded, err := store.Load("migrate-conv")
	if err != nil {
		t.Fatal(err)
	}
	messagesMatch(t, loaded.Messages)

	// A second pass leaves the converted record alone.
	if _, err := store.MigrateSessionLogs(); err != nil {
		t.Fatal(err)
	}
	again := readStoredHeader(t, "migrate-conv")
	if !again.MsgLog || again.MsgSeq != 3 {
		t.Fatalf("second pass disturbed the converted record: MsgLog=%v MsgSeq=%d", again.MsgLog, again.MsgSeq)
	}
}

func TestMigrateSessionLogsClearsLogResidue(t *testing.T) {
	// The migration and the cache run on the faze storage: the file layout
	// has no message log to convert into, so these tests drive the
	// production backend.
	store := &Store{dir: t.TempDir(), st: newFazeStorage()}
	writeLegacyRecord(t, "migrate-residue", legacyMessages())
	db, err := sessiondb.DB()
	if err != nil {
		t.Fatal(err)
	}
	// Residue from an interrupted write: a log record past the transcript.
	txn := db.NewTxn()
	txn.Set(msgLogKey("migrate-residue", 10), zstdEncode([]byte(`{}`)))
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}

	if _, err := store.MigrateSessionLogs(); err != nil {
		t.Fatal(err)
	}
	start, end := msgLogBounds("migrate-residue")
	ents, err := db.Scan(start, end)
	if err != nil {
		t.Fatal(err)
	}
	live := 0
	for _, e := range ents {
		if !e.IsTomb() {
			live++
		}
	}
	if live != 3 {
		t.Fatalf("log holds %d live records after migration, want 3", live)
	}
	loaded, err := store.Load("migrate-residue")
	if err != nil {
		t.Fatal(err)
	}
	messagesMatch(t, loaded.Messages)
}

func TestMigrateSessionLogsLeavesEmptyRecordsAlone(t *testing.T) {
	// The migration and the cache run on the faze storage: the file layout
	// has no message log to convert into, so these tests drive the
	// production backend.
	store := &Store{dir: t.TempDir(), st: newFazeStorage()}
	writeLegacyRecord(t, "migrate-empty", nil)
	if _, err := store.MigrateSessionLogs(); err != nil {
		t.Fatal(err)
	}
	hdr := readStoredHeader(t, "migrate-empty")
	if hdr.MsgLog {
		t.Fatal("a record with no transcript was pointlessly converted")
	}
}

func TestWarmCacheLoadReusesCachedTranscript(t *testing.T) {
	// The migration and the cache run on the faze storage: the file layout
	// has no message log to convert into, so these tests drive the
	// production backend.
	store := &Store{dir: t.TempDir(), st: newFazeStorage()}
	sess := &Session{ID: "warm-load", Messages: legacyMessages()}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	first, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	messagesMatch(t, first.Messages)

	// A cache that disagrees with the record must be ignored, not trusted:
	// poison it with a wrong-length transcript and the load still reads the
	// log.
	fs := store.st.(*fazeStorage)
	fs.cachePut(fs.cacheKey(sess.ID), logState{msgs: []Message{{Role: llm.RoleUser, Content: "poison"}}, inLog: true})
	second, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	messagesMatch(t, second.Messages)
}
