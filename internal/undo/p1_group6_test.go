package undo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUndoTTLAndManifestScope(t *testing.T) {
	dataDir := t.TempDir()
	config := filepath.Join(dataDir, "config.json")
	write(t, config, "old")
	id, err := Take(dataDir, "change", config)
	if err != nil {
		t.Fatal(err)
	}
	// Age the manifest past the retention window: List prunes it.
	manifest := filepath.Join(dir(dataDir), id, "manifest.json")
	raw, _ := os.ReadFile(manifest)
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	snap.CreatedAt = time.Now().Add(-maxAge - time.Hour)
	raw, _ = json.Marshal(snap)
	if err := os.WriteFile(manifest, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if list, _ := List(dataDir); len(list) != 0 {
		t.Fatalf("expired snapshot still listed: %+v", list)
	}
	// A planted manifest naming a path outside the data dir is refused.
	id, err = Take(dataDir, "change", config)
	if err != nil {
		t.Fatal(err)
	}
	manifest = filepath.Join(dir(dataDir), id, "manifest.json")
	raw, _ = os.ReadFile(manifest)
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "victim.txt")
	snap.Files[0].Path = outside
	raw, _ = json.Marshal(snap)
	if err := os.WriteFile(manifest, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(dataDir, id); err == nil {
		t.Fatal("restored manifest path outside data dir")
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatal("outside file was written")
	}
	if err := Delete(dataDir, id); err != nil {
		t.Fatal(err)
	}
}
