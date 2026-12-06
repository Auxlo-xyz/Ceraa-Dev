package compaction

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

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
