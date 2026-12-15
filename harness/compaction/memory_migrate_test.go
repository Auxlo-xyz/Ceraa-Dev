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
// forever, writes carry the new one) and the memory side of the migration
// pass, documents and sidecars alike.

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

func TestMigrateMemoryKeys(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)

	memoryDir := t.TempDir()
	base := sessiondb.DocName(memoryDocNamespace, memoryDir)
	legacy := []byte(`{"session_id":"s1","entries":[{"kind":"fold","seq":1,"at":"2026-01-01T00:00:00Z","summary":"old memory","discarded":[]}]}`)
	if err := sessiondb.DocPut(base+"/s1", legacy); err != nil {
		t.Fatal(err)
	}

	n, err := MigrateMemoryKeys(memoryDir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rewrote %d documents, want 1", n)
	}
	raw, ok, err := sessiondb.DocGet(base + "/s1")
	if err != nil || !ok {
		t.Fatalf("document unreadable after rewrite: %v %v", ok, err)
	}
	var af MemoryFile
	if err := json.Unmarshal(raw, &af); err != nil {
		t.Fatal(err)
	}
	if len(af.Entries) != 1 || af.Entries[0].Memory != "old memory" {
		t.Fatalf("memory memory lost: %+v", af)
	}
	if bytes.Contains(raw, []byte(`"summary":`)) {
		t.Fatalf("legacy key still in the document: %s", raw)
	}

	// Sidecars beside the sessions get the same pass.
	sidecar := filepath.Join(memoryDir, "s2.compacted.json")
	if err := os.WriteFile(sidecar, []byte(`{"session_id":"s2","entries":[{"kind":"fold","seq":1,"summary":"sidecar memory"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err = MigrateMemoryKeys(memoryDir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("sidecar pass rewrote %d documents, want 1", n)
	}
	raw, err = os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"memory":"sidecar memory"`)) {
		t.Fatalf("sidecar not rewritten: %s", raw)
	}

	// Idempotent: a second pass finds nothing to do.
	n, err = MigrateMemoryKeys(memoryDir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("idempotence pass rewrote %d documents, want 0", n)
	}
}

func TestMigrateMemoryKeysAtBootRunsOnce(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)

	memoryDir := t.TempDir()
	base := sessiondb.DocName(memoryDocNamespace, memoryDir)
	legacy := []byte(`{"session_id":"s1","entries":[{"kind":"fold","seq":1,"summary":"old memory"}]}`)
	if err := sessiondb.DocPut(base+"/s1", legacy); err != nil {
		t.Fatal(err)
	}

	MigrateMemoryKeysAtBoot(memoryDir)
	raw, ok, err := sessiondb.DocGet(base + "/s1")
	if err != nil || !ok {
		t.Fatalf("document unreadable after boot pass: %v %v", ok, err)
	}
	if bytes.Contains(raw, []byte(`"summary":`)) {
		t.Fatalf("boot pass did not rewrite the legacy key: %s", raw)
	}
	if _, ok, _ := sessiondb.DocGet(sessiondb.DocName(memoryKeysMarker, memoryDir)); !ok {
		t.Fatal("boot pass left no marker")
	}

	// A later old-key write is skipped by the boot pass (the marker holds)
	// but still converges through the full pass the manual command runs.
	late := []byte(`{"session_id":"s2","entries":[{"kind":"fold","seq":1,"summary":"late memory"}]}`)
	if err := sessiondb.DocPut(base+"/s2", late); err != nil {
		t.Fatal(err)
	}
	MigrateMemoryKeysAtBoot(memoryDir)
	raw, _, _ = sessiondb.DocGet(base + "/s2")
	if !bytes.Contains(raw, []byte(`"summary":`)) {
		t.Fatalf("boot pass ran again despite the marker: %s", raw)
	}
	if n, err := MigrateMemoryKeys(memoryDir); err != nil || n != 1 {
		t.Fatalf("full pass rewrote %d documents (err %v), want 1", n, err)
	}
}

func TestMigrateMemoryNamespacesMovesDocumentsOnce(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)

	memoryDir := t.TempDir()
	oldDoc := sessiondb.DocName(legacyMemoryDocNamespace, memoryDir) + "/s1"
	oldIdx := sessiondb.DocName(legacyMemoryIndexNamespace, memoryDir) + "/s1"
	for _, name := range []string{oldDoc, oldIdx} {
		if err := sessiondb.DocPut(name, []byte(`{"entries":[]}`)); err != nil {
			t.Fatal(err)
		}
	}

	moved, err := MigrateMemoryNamespaces(memoryDir)
	if err != nil || moved != 2 {
		t.Fatalf("moved %d (err %v), want 2", moved, err)
	}
	if _, ok, _ := sessiondb.DocGet(oldDoc); ok {
		t.Fatal("legacy memory document still present")
	}
	if _, ok, _ := sessiondb.DocGet(oldIdx); ok {
		t.Fatal("legacy index document still present")
	}
	if _, ok, _ := sessiondb.DocGet(memoryDocName(memoryDir, "s1")); !ok {
		t.Fatal("memory document not moved")
	}
	if _, ok, _ := sessiondb.DocGet(sessiondb.DocName(memoryIndexNamespace, memoryDir) + "/s1"); !ok {
		t.Fatal("index document not moved")
	}

	// Idempotent: the legacy namespaces are empty now.
	if moved, err := MigrateMemoryNamespaces(memoryDir); err != nil || moved != 0 {
		t.Fatalf("second pass moved %d (err %v), want 0", moved, err)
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

// The split-brain regression: the boot migration moved entries to the
// memory namespace and deleted the legacy originals, while storeMemory
// kept writing the legacy namespace and reads preferred the new one. A
// fold after migration landed where recall never looked, and the index
// was replaced with only the new entry, so matching lost the old half
// too. This stores after migrating and checks recall, open, and matching
// all see both halves.
func TestStoreAfterMigrateStaysVisible(t *testing.T) {
	useFazeDocs(t)
	c, dir, id := memoryCompactor(t)
	legacy := []byte(`{"session_id":"` + id + `","entries":[{"kind":"fold","seq":1,"at":"2026-11-01T10:00:00Z","memory":"Planned the streamleap cutover order.","discarded":[{"role":"user","content":"streamleap cutover first"}]}]}`)
	if err := sessiondb.DocPut(legacyMemoryDocName(dir, id), legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateMemoryNamespaces(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := sessiondb.DocGet(legacyMemoryDocName(dir, id)); ok {
		t.Fatal("migration left the legacy document behind")
	}

	c.storeMemory(id, MemoryEntry{
		Seq:       2,
		Memory:    "Fixed the walnut protocol handshake.",
		Discarded: []sessionstore.Message{{Role: "user", Content: "walnut protocol next"}},
	})

	mf, ok, err := ReadMemory(dir, id)
	if err != nil || !ok || len(mf.Entries) != 2 {
		t.Fatalf("memory after store-after-migrate: ok=%v err=%v entries=%d", ok, err, len(mf.Entries))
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
			t.Fatalf("matching missed %q after store-after-migrate: %+v", query, matches)
		}
	}
}

// A store that already diverged before the fix: migrated entries in the
// memory namespace, newer folds in the legacy one, and an index holding
// only the newer half. Reads merge, the next store converges the store,
// and the migration pass merges instead of overwriting either half.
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

	// The migration pass merges a diverged pair and rebuilds the index,
	// so a store healed at boot matches both halves before any new fold.
	_, dir2, id2 := memoryCompactor(t)
	current2 := []byte(`{"session_id":"` + id2 + `","entries":[{"kind":"fold","seq":1,"at":"2026-11-01T10:00:00Z","memory":"Planned the streamleap cutover order."}]}`)
	legacy2 := []byte(`{"session_id":"` + id2 + `","entries":[{"kind":"fold","seq":2,"at":"2026-11-02T10:00:00Z","memory":"Fixed the walnut protocol handshake."}]}`)
	if err := sessiondb.DocPut(memoryDocName(dir2, id2), current2); err != nil {
		t.Fatal(err)
	}
	if err := sessiondb.DocPut(legacyMemoryDocName(dir2, id2), legacy2); err != nil {
		t.Fatal(err)
	}
	if err := sessiondb.DocPut(memoryIndexDocName(dir2, id2), truncated); err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateMemoryNamespaces(dir2); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := sessiondb.DocGet(legacyMemoryDocName(dir2, id2)); ok {
		t.Fatal("migration left the diverged legacy document behind")
	}
	mf, ok, err = ReadMemory(dir2, id2)
	if err != nil || !ok || len(mf.Entries) != 2 {
		t.Fatalf("migration merge lost entries: ok=%v err=%v entries=%d", ok, err, len(mf.Entries))
	}
	for _, query := range []string{"streamleap cutover", "walnut protocol"} {
		matches := MatchMemories(dir2, config.MemoryQuery{Primary: query})
		found := false
		for _, match := range matches {
			if match.Doc.SessionID == id2 {
				found = true
			}
		}
		if !found {
			t.Fatalf("matching missed %q after migration merge: %+v", query, matches)
		}
	}
}
