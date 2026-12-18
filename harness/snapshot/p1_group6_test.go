package snapshot

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSnapshotRefusesSensitiveAndRestoresPrivate(t *testing.T) {
	root := t.TempDir()
	store, err := New(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(filepath.Join(root, "snapshots")); info.Mode().Perm() != 0o700 {
		t.Fatalf("snapshot dir mode = %o, want 700", info.Mode().Perm())
	}
	env := filepath.Join(root, ".env")
	if err := os.WriteFile(env, []byte("TOKEN=abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Capture(env); err == nil {
		t.Fatal("captured .env")
	}
	file := filepath.Join(root, "code.go")
	if err := os.WriteFile(file, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Capture(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("after"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Revert(entry); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o600 {
		t.Fatalf("restored mode = %o, want 600", info.Mode().Perm())
	}
	// Tampered content and expired captures are refused.
	entry.Content = []byte("planted")
	if err := store.Revert(entry); err == nil {
		t.Fatal("reverted hash-mismatched entry")
	}
	entry.Content = []byte("before")
	entry.Timestamp = time.Now().Add(-48 * time.Hour)
	if err := store.Revert(entry); err == nil {
		t.Fatal("reverted expired entry")
	}
}
