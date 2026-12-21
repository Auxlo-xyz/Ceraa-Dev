//go:build !no_opencode_tls

package sessionstore

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ceraa/internal/sessiondb"
)

// The summary-to-memory key rename moved the JSON keys the storage layer
// writes. These tests pin the byte-exact rewriter, the migration pass over
// the stored records, and its idempotence.

func TestRenameSummaryKeyRewritesOnlyKeys(t *testing.T) {
	in := []byte(`{"id":"s1","messages":[{"content":"a","compaction":{"summary":"old memory"}}],"attempts":[{"id":"a1","kind":"fold","outcome":"succeeded","summary":"did it"}]}`)
	out, changed := RenameSummaryKey(in)
	if !changed {
		t.Fatal("expected a change")
	}
	if !bytes.Contains(out, []byte(`"memory":"old memory"`)) {
		t.Fatalf("checkpoint key not rewritten: %s", out)
	}
	if !bytes.Contains(out, []byte(`"memory":"did it"`)) {
		t.Fatalf("attempt key not rewritten: %s", out)
	}
	if !bytes.Contains(out, []byte(`"attempts"`)) || bytes.Contains(out, []byte(`"summary":`)) {
		t.Fatalf("blob left holding the old key: %s", out)
	}

	// A mention inside message content is escaped, so it is content, not a
	// key, and must survive the pass untouched.
	in = []byte(`{"content":"the json key is \"summary\": not memory"}`)
	out, changed = RenameSummaryKey(in)
	if changed {
		t.Fatalf("content mention rewritten: %s", out)
	}
	if !bytes.Equal(in, out) {
		t.Fatal("blob changed shape")
	}

	// Idempotent: a canonical blob reports no change.
	out, changed = RenameSummaryKey([]byte(`{"memory":"new"}`))
	if changed {
		t.Fatalf("canonical blob rewritten: %s", out)
	}
}

func TestMigrateMemoryKeysRewritesStoredRecords(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")

	db, err := sessiondb.DB()
	if err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"id":"s1","version":3,"messages":[{"content":"hi","compaction":{"summary":"old memory"}}],"attempts":[{"id":"a1","kind":"fold","outcome":"succeeded","summary":"did it"}]}`)
	txn := db.NewTxn()
	txn.Set(sessiondb.SessKey("s1"), gzipEncode(legacy))
	txn.Set(msgLogKey("s1", 1), gzipEncode([]byte(`{"content":"x","compaction":{"summary":"log memory"}}`)))
	txn.Set(msgLogKey("s1", 2), []byte(`{"content":"clean, no key"}`))
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}

	n, err := newFazeStorage().migrateMemoryKeys()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("rewrote %d records, want 2 (one session record, one log record)", n)
	}

	raw, err := db.Get(sessiondb.SessKey("s1"))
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
	if len(sess.Messages) != 1 || sess.Messages[0].Compaction == nil || sess.Messages[0].Compaction.Memory != "old memory" {
		t.Fatalf("checkpoint memory lost in decode: %+v", sess.Messages)
	}
	if len(sess.Attempts) != 1 || sess.Attempts[0].Summary != "did it" {
		t.Fatalf("attempt summary lost in decode: %+v", sess.Attempts)
	}
	// The re-saved form carries the new key, so the record converges.
	out, err := json.Marshal(&sess)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte(`"summary":`)) {
		t.Fatalf("re-marshal still emits the legacy key: %s", out)
	}

	raw, err = db.Get(msgLogKey("s1", 1))
	if err != nil {
		t.Fatal(err)
	}
	plain, err = decodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(plain, []byte(`"memory":"log memory"`)) {
		t.Fatalf("log record not rewritten: %s", plain)
	}

	// The clean record stays untouched, so an idempotent second pass finds
	// nothing to do.
	n, err = newFazeStorage().migrateMemoryKeys()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("second pass rewrote %d records, want 0", n)
	}
}

func TestStructsReadBothKeysAndWriteTheNewOne(t *testing.T) {
	var c CompactionInfo
	if err := json.Unmarshal([]byte(`{"summary":"legacy"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.Memory != "legacy" {
		t.Fatalf("CompactionInfo legacy decode: %+v", c)
	}
	if err := json.Unmarshal([]byte(`{"memory":"current"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.Memory != "current" {
		t.Fatalf("CompactionInfo current decode: %+v", c)
	}

	var a Attempt
	if err := json.Unmarshal([]byte(`{"id":"a1","summary":"legacy attempt"}`), &a); err != nil {
		t.Fatal(err)
	}
	if a.Summary != "legacy attempt" {
		t.Fatalf("Attempt legacy decode: %+v", a)
	}
	out, err := json.Marshal(&a)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(`"memory":"legacy attempt"`)) {
		t.Fatalf("Attempt writes the legacy key: %s", out)
	}
}

// The rename owns three storage shapes only. A frozen tool declaration's
// injected summary property is not one of them: renaming it exposed a
// "memory" field in the shell schema while the tool gate still required
// "summary", and the boot pass re-corrupted it after every save.
func TestRenameSummaryKeyLeavesToolDeclarationsAlone(t *testing.T) {
	in := []byte(`{"id":"s1","tool_window":{"epoch":1,"declarations":[{"name":"bash","parameters":{"type":"object","properties":{"summary":{"type":"string","description":"Required first"},"command":{"type":"string"}},"required":["summary","command"]}}]},"attempts":[{"summary":"one"},{"summary":"two"}],"entries":[{"summary":"entry","discarded":[{"compaction":{"summary":"nested"}}]}]}`)
	out, changed := RenameSummaryKey(in)
	if !changed {
		t.Fatal("expected the storage keys to rewrite")
	}
	for _, want := range []string{
		`"properties":{"summary":{"type":"string"`,
		`"required":["summary","command"]`,
		`"attempts":[{"memory":"one"},{"memory":"two"}]`,
		`"entries":[{"memory":"entry"`,
		`"compaction":{"memory":"nested"}`,
	} {
		if !bytes.Contains(out, []byte(want)) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
	// Idempotent on the result: the declaration summary is not legacy.
	if again, changed := RenameSummaryKey(out); changed {
		t.Fatalf("second pass rewrote: %s", again)
	}
}
