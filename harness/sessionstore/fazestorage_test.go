package sessionstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The faze database is a process-wide singleton opened from CERAA_FAZE_DIR,
// so the directory is fixed once for the whole test binary and the tests
// share the one database with distinct session ids.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "sessdb-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("CERAA_FAZE_DIR", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func writeSessionFile(t *testing.T, dir, id string) {
	t.Helper()
	raw, err := json.Marshal(&Session{ID: id, Version: 3, Title: "carried " + id})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFazeStoreRoundTrip(t *testing.T) {
	store, err := NewFaze(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess := &Session{ID: "faze-rt-1", Version: 3, Title: "round trip"}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	if !store.Exists("faze-rt-1") {
		t.Fatal("Exists false after Save")
	}
	got, err := store.Load("faze-rt-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "round trip" || got.ID != "faze-rt-1" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	// An unknown id reads as a fresh session, same contract as the file store.
	fresh, err := store.Load("faze-rt-missing")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID != "faze-rt-missing" || len(fresh.Messages) != 0 {
		t.Fatalf("unknown id should read fresh: %+v", fresh)
	}
	mt, err := store.LastModified("faze-rt-1")
	if err != nil || mt.IsZero() {
		t.Fatalf("LastModified: %v %v", mt, err)
	}
	ids, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range ids {
		if id == "faze-rt-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("List missing faze-rt-1: %v", ids)
	}
	if err := store.Delete("faze-rt-1"); err != nil {
		t.Fatal(err)
	}
	if store.Exists("faze-rt-1") {
		t.Fatal("Exists true after Delete")
	}
}

func TestFazeImportCarriesFiles(t *testing.T) {
	dir := t.TempDir()
	writeSessionFile(t, dir, "cli-import-1")
	// inbox.json is the Telegram dedup journal, not a session: it must be
	// left alone.
	if err := os.WriteFile(filepath.Join(dir, "inbox.json"), []byte(`{"records":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Sidecars stay files too.
	if err := os.WriteFile(filepath.Join(dir, "cli-import-1.compacted.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewFaze(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Load("cli-import-1")
	if err != nil {
		t.Fatalf("imported session should load: %v", err)
	}
	if sess.Title != "carried cli-import-1" {
		t.Fatalf("import carried wrong content: %+v", sess)
	}
	// The carried file is parked as .pre-faze, both backup and out of the way.
	if _, err := os.Stat(filepath.Join(dir, "cli-import-1.json.pre-faze")); err != nil {
		t.Fatalf("imported file should be parked: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "inbox.json")); err != nil {
		t.Fatalf("inbox.json must stay untouched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cli-import-1.compacted.json")); err != nil {
		t.Fatalf("sidecar must stay untouched: %v", err)
	}
	// A second open over the same dir re-imports nothing and stays clean.
	if _, err := NewFaze(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cli-import-1.json.pre-faze")); err != nil {
		t.Fatalf("parked file should stay parked: %v", err)
	}
}

func TestFazeImportKeepsMtime(t *testing.T) {
	dir := t.TempDir()
	writeSessionFile(t, dir, "cli-import-2")
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "cli-import-2.json"), old, old); err != nil {
		t.Fatal(err)
	}
	store, err := NewFaze(dir)
	if err != nil {
		t.Fatal(err)
	}
	mt, err := store.LastModified("cli-import-2")
	if err != nil {
		t.Fatal(err)
	}
	if d := mt.Sub(old); d < -2*time.Minute || d > 2*time.Minute {
		t.Fatalf("imported mtime drifted: %v vs %v", mt, old)
	}
}

func TestSocketRoundTrip(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "session.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- serveOn(ctx, sock, fazeStorage{}) }()
	// Wait for the listener.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, ok := dialSessionSocket(sock)
	if !ok {
		t.Fatal("socket did not answer the probe")
	}
	store := &Store{dir: t.TempDir(), st: st}
	sess := &Session{ID: "sock-rt-1", Version: 3, Title: "over the socket"}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	if !store.Exists("sock-rt-1") {
		t.Fatal("socket Exists false after Save")
	}
	got, err := store.Load("sock-rt-1")
	if err != nil || got.Title != "over the socket" {
		t.Fatalf("socket round trip: %v %+v", err, got)
	}
	if _, err := store.Load("sock-missing"); err != nil {
		t.Fatalf("unknown id should read fresh over the socket: %v", err)
	}
	ids, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range ids {
		if id == "sock-rt-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("socket List missing sock-rt-1: %v", ids)
	}
	if err := store.Delete("sock-rt-1"); err != nil {
		t.Fatal(err)
	}
	if store.Exists("sock-rt-1") {
		t.Fatal("socket Exists true after Delete")
	}
	// Cancelling the context stops the server and unlinks the socket.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serveOn: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveOn did not stop")
	}
}
