package sessionstore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// sessionBytes marshals a session record the way every save path does: the
// bytes are what storage carries, and the Session shape only comes back
// after a decode.
func sessionBytes(t *testing.T, id, title string) []byte {
	t.Helper()
	raw, err := json.Marshal(&Session{ID: id, Version: 3, Title: title})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeSessionFile(t *testing.T, dir, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, id+".json"), sessionBytes(t, id, "carried "+id), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFazeStorageRoundTrip(t *testing.T) {
	store := newFazeStorage()
	raw := sessionBytes(t, "faze-rt-1", "round trip")
	if err := store.Save("faze-rt-1", raw); err != nil {
		t.Fatal(err)
	}
	if !store.Exists("faze-rt-1") {
		t.Fatal("Exists false after Save")
	}
	got, err := store.Load("faze-rt-1")
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	if err := json.Unmarshal(got, &sess); err != nil {
		t.Fatalf("decode saved bytes: %v", err)
	}
	if sess.Title != "round trip" || sess.ID != "faze-rt-1" {
		t.Fatalf("round trip mismatch: %+v", sess)
	}
	// An unknown id is a miss, not a fresh session: the byte-level contract
	// mirrors the filesystem, and the store above turns it into a fresh read.
	if _, err := store.Load("faze-rt-missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown id should read as ErrNotExist: %v", err)
	}
	mt, err := store.Modified("faze-rt-1")
	if err != nil || mt.IsZero() {
		t.Fatalf("Modified: %v %v", mt, err)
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
	importSessionFiles(dir, newFazeStorage())
	store := newFazeStorage()
	got, err := store.Load("cli-import-1")
	if err != nil {
		t.Fatalf("imported session should load: %v", err)
	}
	var sess Session
	if err := json.Unmarshal(got, &sess); err != nil {
		t.Fatalf("decode imported bytes: %v", err)
	}
	if sess.Title != "carried cli-import-1" {
		t.Fatalf("import carried wrong content: %+v", sess)
	}
	// The carried file is parked as .pre-faze, both backup and out of the way.
	if _, err := os.Stat(filepath.Join(dir, "cli-import-1.json.pre-faze")); err != nil {
		t.Fatalf("imported file should be parked: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cli-import-1.json")); !os.IsNotExist(err) {
		t.Fatalf("imported file should have moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "inbox.json")); err != nil {
		t.Fatalf("inbox.json must stay untouched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cli-import-1.compacted.json")); err != nil {
		t.Fatalf("sidecar must stay untouched: %v", err)
	}
	// A second pass over the same dir imports nothing and stays clean.
	importSessionFiles(dir, newFazeStorage())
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
	importSessionFiles(dir, newFazeStorage())
	mt, err := newFazeStorage().Modified("cli-import-2")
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
	go func() { errCh <- serveOn(ctx, sock, newFazeStorage()) }()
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
	raw := sessionBytes(t, "sock-rt-1", "over the socket")
	if err := st.Save("sock-rt-1", raw); err != nil {
		t.Fatal(err)
	}
	if !st.Exists("sock-rt-1") {
		t.Fatal("socket Exists false after Save")
	}
	got, err := st.Load("sock-rt-1")
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	if err := json.Unmarshal(got, &sess); err != nil {
		t.Fatalf("decode bytes over the socket: %v", err)
	}
	if sess.Title != "over the socket" {
		t.Fatalf("socket round trip mismatch: %+v", sess)
	}
	if _, err := st.Load("sock-missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown id should read as ErrNotExist over the socket: %v", err)
	}
	ids, err := st.List()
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
	if err := st.Delete("sock-rt-1"); err != nil {
		t.Fatal(err)
	}
	if st.Exists("sock-rt-1") {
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

// TestFazeImportFreshness: a session file older than the faze record parks
// without importing, and a strictly newer file carries over, so a stale file
// can never clobber fresher history.
func TestFazeImportFreshness(t *testing.T) {
	fdir := t.TempDir()
	var st storage = newFazeStorage()

	past := time.Now().Add(-2 * time.Hour)
	ms, canMtime := st.(mtimeSetter)
	if !canMtime {
		t.Fatal("fazeStorage does not implement mtimeSetter")
	}
	if err := ms.saveWithMtime("freshness-probe", []byte(`{"id":"freshness-probe","version":3}`), past); err != nil {
		t.Fatal(err)
	}

	oldPath := filepath.Join(fdir, "freshness-probe.json")
	if err := os.WriteFile(oldPath, []byte(`{"id":"freshness-probe","version":3,"title":"older"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := past.Add(-time.Hour)
	if err := os.Chtimes(oldPath, stale, stale); err != nil {
		t.Fatal(err)
	}
	importSessionFiles(fdir, st)
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatal("stale file was not parked")
	}
	raw, err := st.Load("freshness-probe")
	if err != nil || strings.Contains(string(raw), "older") {
		t.Fatalf("stale file was imported: err=%v content=%s", err, raw)
	}

	if err := os.WriteFile(oldPath, []byte(`{"id":"freshness-probe","version":3,"title":"newer"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	importSessionFiles(fdir, st)
	if _, err := os.Stat(oldPath + ".pre-faze"); err != nil {
		t.Fatal("newer file was not parked after import")
	}
	raw2, err := st.Load("freshness-probe")
	if err != nil || !strings.Contains(string(raw2), "newer") {
		t.Fatalf("newer file was not imported: err=%v content=%s", err, raw2)
	}
}
