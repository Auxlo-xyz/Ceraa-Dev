package compaction

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ceraa/internal/sessiondb"
)

// The summary-to-memory key rename moved the JSON key archive documents are
// written under. These tests pin the decode side (the legacy key is accepted
// forever, writes carry the new one) and the archive side of the migration
// pass, documents and sidecars alike.

func TestArchiveEntryReadsBothKeysAndWritesTheNewOne(t *testing.T) {
	var e ArchiveEntry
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
	var e2 ArchiveEntry
	if err := json.Unmarshal([]byte(`{"kind":"fold","seq":2,"memory":"new memory"}`), &e2); err != nil {
		t.Fatal(err)
	}
	if e2.Memory != "new memory" {
		t.Fatalf("new key not read: %+v", e2)
	}
}

func TestMigrateArchiveMemoryKeys(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)

	archiveDir := t.TempDir()
	base := sessiondb.DocName("archive", archiveDir)
	legacy := []byte(`{"session_id":"s1","entries":[{"kind":"fold","seq":1,"at":"2026-01-01T00:00:00Z","summary":"old memory","discarded":[]}]}`)
	if err := sessiondb.DocPut(base+"/s1", legacy); err != nil {
		t.Fatal(err)
	}

	n, err := MigrateArchiveMemoryKeys(archiveDir)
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
	var af ArchiveFile
	if err := json.Unmarshal(raw, &af); err != nil {
		t.Fatal(err)
	}
	if len(af.Entries) != 1 || af.Entries[0].Memory != "old memory" {
		t.Fatalf("archive memory lost: %+v", af)
	}
	if bytes.Contains(raw, []byte(`"summary":`)) {
		t.Fatalf("legacy key still in the document: %s", raw)
	}

	// Sidecars beside the sessions get the same pass.
	sidecar := filepath.Join(archiveDir, "s2.compacted.json")
	if err := os.WriteFile(sidecar, []byte(`{"session_id":"s2","entries":[{"kind":"fold","seq":1,"summary":"sidecar memory"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err = MigrateArchiveMemoryKeys(archiveDir)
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
	n, err = MigrateArchiveMemoryKeys(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("idempotence pass rewrote %d documents, want 0", n)
	}
}

func TestMigrateArchiveMemoryKeysAtBootRunsOnce(t *testing.T) {
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	sessiondb.EnableDocs()
	t.Cleanup(sessiondb.DisableDocs)

	archiveDir := t.TempDir()
	base := sessiondb.DocName("archive", archiveDir)
	legacy := []byte(`{"session_id":"s1","entries":[{"kind":"fold","seq":1,"summary":"old memory"}]}`)
	if err := sessiondb.DocPut(base+"/s1", legacy); err != nil {
		t.Fatal(err)
	}

	MigrateArchiveMemoryKeysAtBoot(archiveDir)
	raw, ok, err := sessiondb.DocGet(base + "/s1")
	if err != nil || !ok {
		t.Fatalf("document unreadable after boot pass: %v %v", ok, err)
	}
	if bytes.Contains(raw, []byte(`"summary":`)) {
		t.Fatalf("boot pass did not rewrite the legacy key: %s", raw)
	}
	if _, ok, _ := sessiondb.DocGet(sessiondb.DocName("archive-migrated", archiveDir)); !ok {
		t.Fatal("boot pass left no marker")
	}

	// A later old-key write is skipped by the boot pass (the marker holds)
	// but still converges through the full pass the manual command runs.
	late := []byte(`{"session_id":"s2","entries":[{"kind":"fold","seq":1,"summary":"late memory"}]}`)
	if err := sessiondb.DocPut(base+"/s2", late); err != nil {
		t.Fatal(err)
	}
	MigrateArchiveMemoryKeysAtBoot(archiveDir)
	raw, _, _ = sessiondb.DocGet(base + "/s2")
	if !bytes.Contains(raw, []byte(`"summary":`)) {
		t.Fatalf("boot pass ran again despite the marker: %s", raw)
	}
	if n, err := MigrateArchiveMemoryKeys(archiveDir); err != nil || n != 1 {
		t.Fatalf("full pass rewrote %d documents (err %v), want 1", n, err)
	}
}
