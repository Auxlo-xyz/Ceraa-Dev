package snapshot

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCaptureAndRevertLatest(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := New(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Capture(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("after"), 0o644); err != nil {
		t.Fatal(err)
	}
	entry, err := store.RevertLatest(file)
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil {
		t.Fatal("expected snapshot entry")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "before" {
		t.Fatalf("content = %q", data)
	}
}

func TestRevertMissingFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "new.txt")
	store, err := New(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Capture(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("created"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevertLatest(file); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("expected file removal, stat error = %v", err)
	}
}

func TestPruneRemovesOnlyExpiredSnapshots(t *testing.T) {
	root := t.TempDir()
	store, err := New(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(store.dir, "old-1.snap")
	fresh := filepath.Join(store.dir, "fresh-2.snap")
	for _, path := range []string{old, fresh} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	removed, err := store.Prune(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the expired snapshot survived: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the fresh snapshot was removed: %v", err)
	}
}

func TestPruneDisabledForNonPositiveWindow(t *testing.T) {
	root := t.TempDir()
	store, err := New(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.dir, "old-1.snap")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.Prune(0); err != nil || removed != 0 {
		t.Fatalf("Prune(0) = %d, %v; want 0, nil", removed, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("a disabled prune removed the snapshot: %v", err)
	}
}

func TestMaxAgeFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
	}{
		{"", DefaultMaxAge},
		{"2h", 2 * time.Hour},
		{"nonsense", DefaultMaxAge},
		{"0", 0},
		{"-1h", 0},
	}
	for _, c := range cases {
		t.Setenv("CERAA_SNAPSHOT_MAX_AGE", c.raw)
		if got := MaxAgeFromEnv(); got != c.want {
			t.Errorf("MaxAgeFromEnv(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}

func TestNewSweepsExpiredSnapshots(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snapshots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "old-1.snap")
	if err := os.WriteFile(old, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERAA_SNAPSHOT_MAX_AGE", "1h")
	pruneMu.Lock()
	lastPrune = time.Time{}
	pruneMu.Unlock()
	if _, err := New(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("opening the store did not sweep the expired snapshot: %v", err)
	}
}
