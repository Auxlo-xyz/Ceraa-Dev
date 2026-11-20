package provision

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The library digest check is the whole functional test a .so gets: it cannot
// be asked its version the way a CLI can, so the pinned digest has to catch a
// truncated download and a corrupted one.
func TestTheLibraryDigestCheckAcceptsOnlyThePinnedCopy(t *testing.T) {
	dir := t.TempDir()
	body := []byte("library bytes")
	sum := sha256.Sum256(body)
	c := companion{name: "faze-cdylib", wantSHA256: hex.EncodeToString(sum[:]), wantSize: int64(len(body))}

	path := filepath.Join(dir, "libfaze_cdylib.so")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if !fileDigestMatches(path, c) {
		t.Error("a matching copy did not verify")
	}
	if fileDigestMatches(filepath.Join(dir, "absent.so"), c) {
		t.Error("a missing file verified")
	}
	bad := append([]byte(nil), body...)
	bad[0] ^= 0xff
	corrupt := filepath.Join(dir, "corrupt.so")
	if err := os.WriteFile(corrupt, bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if fileDigestMatches(corrupt, c) {
		t.Error("a corrupted copy verified")
	}
	short := filepath.Join(dir, "short.so")
	if err := os.WriteFile(short, body[:len(body)-1], 0o644); err != nil {
		t.Fatal(err)
	}
	if fileDigestMatches(short, c) {
		t.Error("a truncated copy verified")
	}
}

// The pinned library entry has to carry its own on-disk name, a real digest
// and a size, and name the file it fetches.
func TestTheLibraryEntryIsPinnedConsistently(t *testing.T) {
	found := 0
	for _, c := range companions {
		if !c.library {
			continue
		}
		found++
		if c.file == "" {
			t.Errorf("%s names no on-disk file", c.name)
		}
		if decoded, err := hex.DecodeString(c.wantSHA256); err != nil || len(decoded) != 32 {
			t.Errorf("%s carries %q, not a sha256 digest", c.name, c.wantSHA256)
		}
		if c.wantSize <= 0 {
			t.Errorf("%s carries no size", c.name)
		}
		if !strings.HasSuffix(c.asset, c.file) {
			t.Errorf("%s fetches %q, which does not end in its own file name", c.name, c.asset)
		}
	}
	if found != 1 {
		t.Errorf("expected exactly one library companion, found %d", found)
	}
}

// A heal lands the library next to the binary with the pinned bytes, mode
// 0644, and reports it.
func TestEnsureLibraryHealsBesideTheBinary(t *testing.T) {
	oldSelf := selfDir
	dir := t.TempDir()
	selfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { selfDir = oldSelf })

	lib := []byte("cdylib bytes")
	sum := sha256.Sum256(lib)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(lib)
	}))
	defer srv.Close()
	c := companion{
		name: "test-lib", library: true, version: "9.9.9",
		repo: srv.URL, asset: "dist/libtest.so",
		wantSHA256: hex.EncodeToString(sum[:]), wantSize: int64(len(lib)),
	}
	companionStates["test-lib"] = &companionState{}
	defer delete(companionStates, "test-lib")

	ok, note := ensureLibrary(c)
	if !ok {
		t.Fatalf("ensureLibrary: %v", note)
	}
	got, err := os.ReadFile(filepath.Join(dir, "test-lib"))
	if err != nil || string(got) != string(lib) {
		t.Fatalf("the healed copy is wrong: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "test-lib"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode())
	}
	if !strings.Contains(note, "provisioned") {
		t.Errorf("note = %q, want it to say what was provisioned", note)
	}
}

// A copy already beside the binary with the pinned digest wins without a
// download, and the note stays empty the way a found CLI's does.
func TestEnsureLibraryUsesTheCopyNextToTheBinary(t *testing.T) {
	oldSelf := selfDir
	dir := t.TempDir()
	selfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { selfDir = oldSelf })

	lib := []byte("cdylib bytes")
	sum := sha256.Sum256(lib)
	if err := os.WriteFile(filepath.Join(dir, "test-lib2"), lib, 0o644); err != nil {
		t.Fatal(err)
	}
	c := companion{
		name: "test-lib2", library: true,
		wantSHA256: hex.EncodeToString(sum[:]), wantSize: int64(len(lib)),
	}
	companionStates["test-lib2"] = &companionState{}
	defer delete(companionStates, "test-lib2")

	ok, note := ensureLibrary(c)
	if !ok || note != "" {
		t.Fatalf("ok=%v note=%q, want found-with-empty-note", ok, note)
	}
}
