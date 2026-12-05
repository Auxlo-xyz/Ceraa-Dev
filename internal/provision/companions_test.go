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

// binaryDistRef parses the ref out of CERAA_BIN_URL and comes back empty when
// the variable carries nothing it understands.
func TestBinaryDistRefParsesTheRunningBinaryURL(t *testing.T) {
	t.Setenv("CERAA_BIN_URL", "https://gitlab.com/auxloxyz/ceraa/-/raw/dist-v1.3.9/dist/ceraa-linux-amd64.upx")
	if got := binaryDistRef(); got != "dist-v1.3.9" {
		t.Fatalf("binaryDistRef = %q, want dist-v1.3.9", got)
	}
	t.Setenv("CERAA_BIN_URL", "")
	if got := binaryDistRef(); got != "" {
		t.Fatalf("binaryDistRef with no URL = %q, want empty", got)
	}
	t.Setenv("CERAA_BIN_URL", "https://example.com/no-raw-marker")
	if got := binaryDistRef(); got != "" {
		t.Fatalf("binaryDistRef with a foreign URL = %q, want empty", got)
	}
}

// When the pinned URL is gone, ensureLibrary heals from the dist branch the
// running binary came from (CERAA_BIN_URL), accepting a real ELF object
// without the pinned digest, and says so in the note.
func TestEnsureLibraryFallsBackToTheBinaryDistBranch(t *testing.T) {
	oldSelf := selfDir
	dir := t.TempDir()
	selfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { selfDir = oldSelf })

	lib := append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 2048)...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(lib)
	}))
	defer srv.Close()
	t.Setenv("CERAA_BIN_URL", srv.URL+"/-/raw/dist-v1.3.9/dist/ceraa-linux-amd64.upx")
	c := companion{
		name: "test-lib3", library: true, version: "9.9.9",
		repo: srv.URL, asset: "dist/libtest3.so",
		wantSHA256: strings.Repeat("0", 64), wantSize: 1,
	}
	companionStates["test-lib3"] = &companionState{}
	defer delete(companionStates, "test-lib3")

	ok, note := ensureLibrary(c)
	if !ok {
		t.Fatalf("ensureLibrary fallback: %v", note)
	}
	got, err := os.ReadFile(filepath.Join(dir, "test-lib3"))
	if err != nil || string(got) != string(lib) {
		t.Fatalf("the fallback copy is wrong: %v", err)
	}
	if !strings.Contains(note, "dist-v1.3.9 fallback") {
		t.Errorf("note = %q, want it to name the fallback branch", note)
	}
}

// A fallback that serves an error page instead of a library is refused: the
// note carries both failures and nothing lands beside the binary.
func TestEnsureLibraryRefusesANonElfFallback(t *testing.T) {
	oldSelf := selfDir
	dir := t.TempDir()
	selfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { selfDir = oldSelf })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html>404 Not Found</html>"))
	}))
	defer srv.Close()
	t.Setenv("CERAA_BIN_URL", srv.URL+"/-/raw/dist-v1.3.9/dist/ceraa-linux-amd64.upx")
	c := companion{
		name: "test-lib4", library: true, version: "9.9.9",
		repo: srv.URL, asset: "dist/libtest4.so",
		wantSHA256: strings.Repeat("0", 64), wantSize: 1,
	}
	companionStates["test-lib4"] = &companionState{}
	defer delete(companionStates, "test-lib4")

	ok, note := ensureLibrary(c)
	if ok {
		t.Fatalf("ensureLibrary accepted a non-ELF fallback")
	}
	if !strings.Contains(note, "could not provision") || !strings.Contains(note, "fallback") {
		t.Errorf("note = %q, want both failures named", note)
	}
	if _, err := os.Stat(filepath.Join(dir, "test-lib4")); !os.IsNotExist(err) {
		t.Errorf("a file landed beside the binary anyway: %v", err)
	}
}

// The newest release wins regardless of the order GitLab returns them in,
// and tags that are not plain major.minor.patch are ignored rather than
// sorting above a real release.
func TestNewestTagPicksTheHighestRealRelease(t *testing.T) {
	cases := []struct {
		tags []string
		want string
	}{
		{[]string{"v0.1.2", "v0.2.0", "v0.1.10"}, "v0.2.0"},
		{[]string{"v0.2.0", "v0.10.0", "v0.9.9"}, "v0.10.0"},
		{[]string{"v0.3.0-rc1", "v0.2.1"}, "v0.2.1"},
		{[]string{"nightly", "v1.0.0"}, "v1.0.0"},
		{[]string{"v1"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := newestTag(c.tags); got != c.want {
			t.Errorf("newestTag(%v) = %q, want %q", c.tags, got, c.want)
		}
	}
}

// Proves the companion path resolves the newest release and installs it,
// rather than only compiling. Gated: it hits the network and runs the
// downloaded binary.
func TestLiveProvisionOcellus(t *testing.T) {
	if os.Getenv("CERAA_LIVE_PROVISION") != "1" {
		t.Skip("set CERAA_LIVE_PROVISION=1; fetches the real release")
	}
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("PATH", "/nonexistent-for-this-test")
	companionStates["ocellus"] = &companionState{}
	defer delete(companionStates, "ocellus")
	ok, note := ensureCompanion(companions[0])
	if !ok {
		t.Fatal("provisioning failed: " + note)
	}
	t.Log("ocellus: " + note)
}
