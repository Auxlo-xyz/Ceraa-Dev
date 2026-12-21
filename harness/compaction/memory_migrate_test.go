package compaction

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/sessiondb"
)

// The summary-to-memory key rename moved the JSON key memory documents are
// written under. These tests pin the decode side (the legacy key is accepted
// forever, writes carry the new one) and the legacy-namespace read merge:
// the boot migration passes are retired, so a document still sitting in the
// legacy namespace must stay visible through reads and converge on store.

func TestMemoryEntryReadsBothKeysAndWritesTheNewOne(t *testing.T) {
	var e MemoryEntry
	if err := json.Unmarshal([]byte(`{"kind":"fold","seq":1,"summary":"old memory"}`), &e); err != nil {
		t.Fatal(err)
	}
	if e.Memory != "old memory" {
		t.Fatalf("legacy summary not read: %+v", e)
	}
	out, err := json.Marshal(&e)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(`"memory":"old memory"`)) {
		t.Fatalf("write side not on the new key: %s", out)
	}
	if bytes.Contains(out, []byte(`"summary"`)) {
		t.Fatalf("write side still emits the legacy key: %s", out)
	}
	var e2 MemoryEntry
	if err := json.Unmarshal([]byte(`{"kind":"fold","seq":2,"memory":"new memory"}`), &e2); err != nil {
		t.Fatal(err)
	}
	if e2.Memory != "new memory" {
		t.Fatalf("new key not read: %+v", e2)
	}
}

func TestReadMemoryFallsBackToTheLegacyNamespace(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)

	dir := t.TempDir()
	raw := []byte(`{"session_id":"s1","entries":[{"kind":"fold","seq":1,"memory":"kept"}]}`)
	if err := sessiondb.DocPut(legacyMemoryDocName(dir, "s1"), raw); err != nil {
		t.Fatal(err)
	}

	mf, ok, err := ReadMemory(dir, "s1")
	if err != nil || !ok || len(mf.Entries) != 1 || mf.Entries[0].Memory != "kept" {
		t.Fatalf("legacy memory not read: ok=%v err=%v %+v", ok, err, mf)
	}
	if ids := memorySessionIDs(dir); len(ids) != 1 || ids[0] != "s1" {
		t.Fatalf("legacy session not listed: %v", ids)
	}
}

// The split-brain regression: entries in the legacy namespace and newer
// folds in the memory namespace must both stay visible, and the next
// store must converge the pair instead of writing where recall never
// looks. This stores over a legacy document and checks recall, open,
// and matching all see both halves.
func TestStoreAfterLegacyDocStaysVisible(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	legacy := []byte(`{"session_id":"` + id + `","entries":[{"kind":"fold","seq":1,"at":"2026-11-01T10:00:00Z","memory":"Planned the streamleap cutover order.","discarded":[{"role":"user","content":"streamleap cutover first"}]}]}`)
	if err := sessiondb.DocPut(legacyMemoryDocName(dir, id), legacy); err != nil {
		t.Fatal(err)
	}
	c.storeMemory(id, MemoryEntry{
		Seq:       2,
		Memory:    "Fixed the walnut protocol handshake.",
		Discarded: []sessionstore.Message{{Role: "user", Content: "walnut protocol next"}},
	})

	mf, ok, err := ReadMemory(dir, id)
	if err != nil || !ok || len(mf.Entries) != 2 {
		t.Fatalf("memory after store over legacy doc: ok=%v err=%v entries=%d", ok, err, len(mf.Entries))
	}
	if mf.Entries[0].Seq != 1 || mf.Entries[1].Seq != 2 {
		t.Fatalf("entries out of order: %+v", mf.Entries)
	}
	if _, ok, _ := sessiondb.DocGet(legacyMemoryDocName(dir, id)); ok {
		t.Fatal("the new fold landed in the legacy namespace again")
	}
	search, err := SearchMemory(dir, id, "walnut", RecallOptions{})
	if err != nil || !strings.Contains(search, "entry 1") {
		t.Fatalf("recall search missed the post-migration fold: %q err=%v", search, err)
	}
	opened, err := OpenMemory(dir, id, 1)
	if err != nil || !strings.Contains(opened, "walnut protocol") {
		t.Fatalf("recall open missed the post-migration fold: %q err=%v", opened, err)
	}
	for _, query := range []string{"streamleap cutover", "walnut protocol"} {
		matches := MatchMemories(dir, config.MemoryQuery{Primary: query})
		found := false
		for _, match := range matches {
			if match.Doc.SessionID == id {
				found = true
			}
		}
		if !found {
			t.Fatalf("matching missed %q after store over legacy doc: %+v", query, matches)
		}
	}
}

// A store that already diverged: entries in the memory namespace, newer
// folds in the legacy one, and an index holding only the newer half.
// Reads merge and the next store converges the store instead of
// overwriting either half.
func TestDivergedMemoryStoreMerges(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	current := []byte(`{"session_id":"` + id + `","entries":[{"kind":"fold","seq":1,"at":"2026-11-01T10:00:00Z","memory":"Planned the streamleap cutover order."}]}`)
	legacy := []byte(`{"session_id":"` + id + `","entries":[{"kind":"fold","seq":2,"at":"2026-11-02T10:00:00Z","memory":"Fixed the walnut protocol handshake."}]}`)
	if err := sessiondb.DocPut(memoryDocName(dir, id), current); err != nil {
		t.Fatal(err)
	}
	if err := sessiondb.DocPut(legacyMemoryDocName(dir, id), legacy); err != nil {
		t.Fatal(err)
	}
	// The truncated index the buggy writer left: only the newer half.
	truncated := []byte(`{"session_id":"` + id + `","entries":[{"kind":"fold","seq":2,"at":"2026-11-02T10:00:00Z","memory":"Fixed the walnut protocol handshake."}]}`)
	if err := sessiondb.DocPut(memoryIndexDocName(dir, id), truncated); err != nil {
		t.Fatal(err)
	}

	mf, ok, err := ReadMemory(dir, id)
	if err != nil || !ok || len(mf.Entries) != 2 || mf.Entries[0].Seq != 1 || mf.Entries[1].Seq != 2 {
		t.Fatalf("diverged read did not merge: ok=%v err=%v %+v", ok, err, mf.Entries)
	}

	c.storeMemory(id, MemoryEntry{Seq: 3, Memory: "Shipped the juniper ledger export."})
	mf, ok, err = ReadMemory(dir, id)
	if err != nil || !ok || len(mf.Entries) != 3 {
		t.Fatalf("store on a diverged store lost entries: ok=%v err=%v entries=%d", ok, err, len(mf.Entries))
	}
	if _, ok, _ := sessiondb.DocGet(legacyMemoryDocName(dir, id)); ok {
		t.Fatal("legacy document survived the converging store")
	}
	for _, query := range []string{"streamleap cutover", "walnut protocol", "juniper ledger"} {
		matches := MatchMemories(dir, config.MemoryQuery{Primary: query})
		found := false
		for _, match := range matches {
			if match.Doc.SessionID == id {
				found = true
			}
		}
		if !found {
			t.Fatalf("matching missed %q on the healed store: %+v", query, matches)
		}
	}

}
