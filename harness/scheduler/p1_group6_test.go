package scheduler

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSchedulerStateIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "scheduler.json")
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Add(Job{ID: "j", RunAt: time.Now().Add(time.Hour), Prompt: "secret prompt"}); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Fatalf("scheduler dir mode = %o, want 700", info.Mode().Perm())
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("scheduler.json mode = %o, want 600", info.Mode().Perm())
	}
}
