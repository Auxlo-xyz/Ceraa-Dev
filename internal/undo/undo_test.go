package undo

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A snapshot restores the old contents and removes a file the change created.
func TestRestorePutsFilesBack(t *testing.T) {
	dataDir := t.TempDir()
	config := filepath.Join(dataDir, "config.json")
	secrets := filepath.Join(dataDir, "secrets.json")
	write(t, config, "old config")
	// secrets.json does not exist yet: restoring must delete it afterwards.

	if _, err := Take(dataDir, "secret migrate", config, secrets); err != nil {
		t.Fatal(err)
	}
	write(t, config, "new config")
	write(t, secrets, "new secrets")

	snap, err := Restore(dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Label != "secret migrate" {
		t.Fatalf("restored %q", snap.Label)
	}
	if got := readFile(t, config); got != "old config" {
		t.Fatalf("config = %q", got)
	}
	if _, err := os.Stat(secrets); !os.IsNotExist(err) {
		t.Fatalf("secrets.json should have been removed, err = %v", err)
	}
	if list, _ := List(dataDir); len(list) != 0 {
		t.Fatalf("snapshot still listed after restore: %+v", list)
	}
}

// Snapshots are listed newest first and the journal is capped.
func TestListIsNewestFirstAndCapped(t *testing.T) {
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "config.json")
	write(t, path, "v0")
	for i := 0; i < maxSnapshots+5; i++ {
		write(t, path, "v"+string(rune('a'+i%26)))
		if _, err := Take(dataDir, "change", path); err != nil {
			t.Fatal(err)
		}
	}
	list, err := List(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != maxSnapshots {
		t.Fatalf("journal has %d snapshots, want %d", len(list), maxSnapshots)
	}
	if !list[0].CreatedAt.After(list[len(list)-1].CreatedAt) {
		t.Fatal("snapshots are not newest first")
	}
}

// Restoring an id that is not in the journal is an error, not a silent
// restore of something else.
func TestRestoreUnknownIDFails(t *testing.T) {
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "config.json")
	write(t, path, "v1")
	if _, err := Take(dataDir, "change", path); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(dataDir, "no-such-snapshot"); err == nil {
		t.Fatal("restoring an unknown id succeeded")
	}
}
