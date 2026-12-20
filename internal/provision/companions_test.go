package provision

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGitHub serves the three routes resolution uses: the latest
// redirect, SHA256SUMS and the asset itself, for one repo and version.
func fakeGitHub(t *testing.T, repo, version string, assets map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/"+repo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/"+repo+"/releases/tag/v"+version, http.StatusFound)
	})
	for name, body := range assets {
		body := body
		mux.HandleFunc("/"+repo+"/releases/download/v"+version+"/"+name,
			func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) })
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	old := githubBaseURL
	githubBaseURL = srv.URL
	t.Cleanup(func() { githubBaseURL = old })
	return srv
}

func sumsFor(name string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(hex.EncodeToString(sum[:]) + "  " + name + "\n")
}

func tarGz(t *testing.T, entry string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: entry, Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func elfLib() []byte {
	return append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 2048)...)
}

func libraryCompanion() companion {
	return companion{
		name: "test-faze", file: "libfaze_cdylib.so", library: true,
		repo: "EmperorMK/Faze", floorVersion: "0.3.0", ceilingVersion: "1.0.0",
	}
}

func useSelfDir(t *testing.T) string {
	t.Helper()
	oldSelf := selfDir
	dir := t.TempDir()
	selfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { selfDir = oldSelf })
	t.Setenv("CERAA_HOME", t.TempDir())
	return dir
}

func freshState(t *testing.T, name string) {
	t.Helper()
	companionStates[name] = &companionState{}
	t.Cleanup(func() { delete(companionStates, name) })
}

// The latest redirect names the version, with no API call involved.
func TestResolveLatestVersionParsesTheRedirect(t *testing.T) {
	fakeGitHub(t, "EmperorMK/ocellus", "0.3.0", nil)
	version, err := resolveLatestVersion("EmperorMK/ocellus")
	if err != nil || version != "0.3.0" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	if _, err := resolveLatestVersion("EmperorMK/anomis"); err == nil {
		t.Error("a repo with no release resolved anyway")
	}
}

// Version ordering and the compatible range gate.
func TestVersionCompareAndRange(t *testing.T) {
	if !versionNewer("0.4.0", "0.3.9") || versionNewer("0.3.0", "0.3.0") || versionNewer("0.2.0", "0.3.0") {
		t.Error("versionNewer ordering is wrong")
	}
	if !versionInRange("0.4.0", "0.3.0", "1.0.0") {
		t.Error("0.4.0 should be in range")
	}
	if versionInRange("0.2.9", "0.3.0", "1.0.0") {
		t.Error("below the floor was accepted")
	}
	if versionInRange("1.0.0", "0.3.0", "1.0.0") {
		t.Error("at the ceiling was accepted")
	}
	if _, ok := parseVersion("0.4.0-rc1"); ok {
		t.Error("a prerelease tag parsed as a version")
	}
}

// A fresh box heals the library from the latest Faze release tarball,
// verified against its SHA256SUMS, mode 0644, beside the binary.
func TestEnsureLibraryInstallsLatestRelease(t *testing.T) {
	dir := useSelfDir(t)
	lib := elfLib()
	asset := "faze-cdylib-0.4.0-linux-amd64.tar.gz"
	archive := tarGz(t, "libfaze_cdylib.so", lib)
	fakeGitHub(t, "EmperorMK/Faze", "0.4.0", map[string][]byte{
		asset: archive, "SHA256SUMS": sumsFor(asset, archive),
	})
	freshState(t, "test-faze")
	ok, note := ensureLibrary(libraryCompanion())
	if !ok {
		t.Fatalf("ensureLibrary: %v", note)
	}
	got, err := os.ReadFile(filepath.Join(dir, "libfaze_cdylib.so"))
	if err != nil || !bytes.Equal(got, lib) {
		t.Fatalf("installed library is wrong: %v", err)
	}
	info, _ := os.Stat(filepath.Join(dir, "libfaze_cdylib.so"))
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
	if cachedVersion("test-faze") != "0.4.0" {
		t.Errorf("cache version = %q, want 0.4.0", cachedVersion("test-faze"))
	}
}

// Missing release assets (the state while assets are being attached)
// keep an existing library and say so; nothing is replaced.
func TestEnsureLibraryKeepsExistingWhenAssetsMissing(t *testing.T) {
	dir := useSelfDir(t)
	lib := elfLib()
	if err := os.WriteFile(filepath.Join(dir, "libfaze_cdylib.so"), lib, 0o644); err != nil {
		t.Fatal(err)
	}
	recordInstalled("test-faze", "0.3.0")
	// Backdate the check so resolution runs again.
	cache := loadCompanionCache()
	entry := cache["test-faze"]
	entry.CheckedAt = time.Now().Add(-48 * time.Hour)
	cache["test-faze"] = entry
	saveCompanionCache(cache)
	fakeGitHub(t, "EmperorMK/Faze", "0.4.0", nil) // release exists, no assets
	freshState(t, "test-faze")
	ok, note := ensureLibrary(libraryCompanion())
	if !ok || !strings.Contains(note, "keeping the installed") {
		t.Fatalf("ok=%v note=%q, want kept-with-note", ok, note)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "libfaze_cdylib.so"))
	if !bytes.Equal(got, lib) {
		t.Error("the existing library was replaced")
	}
}

// A digest mismatch refuses the download and keeps the existing library.
func TestEnsureLibraryRefusesDigestMismatch(t *testing.T) {
	dir := useSelfDir(t)
	lib := elfLib()
	if err := os.WriteFile(filepath.Join(dir, "libfaze_cdylib.so"), lib, 0o644); err != nil {
		t.Fatal(err)
	}
	recordInstalled("test-faze", "0.3.0")
	cache := loadCompanionCache()
	entry := cache["test-faze"]
	entry.CheckedAt = time.Now().Add(-48 * time.Hour)
	cache["test-faze"] = entry
	saveCompanionCache(cache)
	asset := "faze-cdylib-0.4.0-linux-amd64.tar.gz"
	archive := tarGz(t, "libfaze_cdylib.so", elfLib())
	fakeGitHub(t, "EmperorMK/Faze", "0.4.0", map[string][]byte{
		asset: archive, "SHA256SUMS": sumsFor(asset, []byte("different bytes")),
	})
	freshState(t, "test-faze")
	ok, note := ensureLibrary(libraryCompanion())
	if !ok || !strings.Contains(note, "digest mismatch") {
		t.Fatalf("ok=%v note=%q, want digest mismatch named", ok, note)
	}
}

// Never downgrade: a newer installed library survives an older latest,
// and an out-of-range latest is refused the same way.
func TestEnsureLibraryNeverDowngradesOrLeavesTheRange(t *testing.T) {
	for _, latest := range []string{"0.3.0", "1.0.0", "0.2.0"} {
		dir := useSelfDir(t)
		lib := elfLib()
		if err := os.WriteFile(filepath.Join(dir, "libfaze_cdylib.so"), lib, 0o644); err != nil {
			t.Fatal(err)
		}
		recordInstalled("test-faze", "0.4.0")
		cache := loadCompanionCache()
		entry := cache["test-faze"]
		entry.CheckedAt = time.Now().Add(-48 * time.Hour)
		cache["test-faze"] = entry
		saveCompanionCache(cache)
		asset := fmt.Sprintf("faze-cdylib-%s-linux-amd64.tar.gz", latest)
		archive := tarGz(t, "libfaze_cdylib.so", []byte{0x7f, 'E', 'L', 'F', 9})
		fakeGitHub(t, "EmperorMK/Faze", latest, map[string][]byte{
			asset: archive, "SHA256SUMS": sumsFor(asset, archive),
		})
		freshState(t, "test-faze")
		ok, _ := ensureLibrary(libraryCompanion())
		if !ok {
			t.Fatalf("latest %s: ensureLibrary failed", latest)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "libfaze_cdylib.so"))
		if !bytes.Equal(got, lib) {
			t.Errorf("latest %s replaced the installed library", latest)
		}
	}
}

// No library and no release assets: the pinned bootstrap copy heals a
// fresh install, verified against its compiled-in digest.
func TestEnsureLibraryBootstrapFallback(t *testing.T) {
	dir := useSelfDir(t)
	lib := elfLib()
	sum := sha256.Sum256(lib)
	fakeGitHub(t, "EmperorMK/Faze", "0.4.0", nil)
	c := libraryCompanion()
	c.bootstrapURL = serveBytes(t, lib)
	c.bootstrapSHA256 = hex.EncodeToString(sum[:])
	c.bootstrapSize = int64(len(lib))
	freshState(t, "test-faze")
	ok, note := ensureLibrary(c)
	if !ok || !strings.Contains(note, "bootstrap") {
		t.Fatalf("ok=%v note=%q, want bootstrap heal", ok, note)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "libfaze_cdylib.so"))
	if !bytes.Equal(got, lib) {
		t.Error("bootstrap copy is wrong")
	}
}

// The library entry carries the range and bootstrap pin consistently.
func TestTheLibraryEntryIsConsistent(t *testing.T) {
	found := 0
	for _, c := range companions {
		if !c.library {
			continue
		}
		found++
		if c.file == "" || c.repo == "" {
			t.Errorf("%s is missing its file or repo", c.name)
		}
		if !versionInRange("0.4.0", c.floorVersion, c.ceilingVersion) {
			t.Errorf("range %s to %s excludes the current faze line", c.floorVersion, c.ceilingVersion)
		}
		if decoded, err := hex.DecodeString(c.bootstrapSHA256); err != nil || len(decoded) != 32 {
			t.Errorf("bootstrap digest %q is not a sha256", c.bootstrapSHA256)
		}
		if c.bootstrapSize <= 0 || c.bootstrapURL == "" {
			t.Error("bootstrap fallback is incomplete")
		}
		if got := c.assetName("0.4.0"); got != "faze-cdylib-0.4.0-linux-amd64.tar.gz" {
			t.Errorf("assetName = %q", got)
		}
	}
	if found != 1 {
		t.Errorf("expected exactly one library companion, found %d", found)
	}
	for _, c := range companions {
		if strings.Contains(c.repo, "gitlab") {
			t.Errorf("%s still resolves through GitLab", c.name)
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

// A companion download lands at its intended mode, set explicitly after
// verification, and a pre-planted symlink at the old predictable partial
// path is neither followed nor replaced: the temporary file is
// unpredictable, so there is no fixed name to plant.
func TestDownloadCompanionInstallsAtTheIntendedMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ocellus")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("do not touch"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, target+".download"); err != nil {
		t.Fatal(err)
	}
	body := []byte("companion bytes")
	sum := sha256.Sum256(body)
	if err := downloadCompanion(serveBytes(t, body), target, hex.EncodeToString(sum[:]), 0, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755 set explicitly, whatever the umask", info.Mode().Perm())
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "do not touch" {
		t.Errorf("the planted symlink was followed: victim = %q, %v", got, err)
	}
	if entries := dirEntries(t, dir); len(entries) != 3 {
		t.Errorf("entries = %v, want the target, the victim and the untouched symlink", entries)
	}
}

// A digest mismatch, a truncated body and an oversized body are all
// refused with nothing left behind: no target, no partial.
func TestDownloadCompanionRefusalsLeaveNothingBehind(t *testing.T) {
	body := []byte("exactly these companion bytes")
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	cases := map[string]struct {
		served   []byte
		wantSize int64
		want     string
	}{
		"digest mismatch": {[]byte("exactly these companion bytex"), 0, "digest mismatch"},
		"truncated":       {body[:len(body)-1], int64(len(body)), "want"},
		"oversized":       {append(append([]byte{}, body...), '!'), int64(len(body)), "cap"},
	}
	for name, tc := range cases {
		dir := t.TempDir()
		target := filepath.Join(dir, "ocellus")
		err := downloadCompanion(serveBytes(t, tc.served), target, digest, tc.wantSize, 0o755)
		if err == nil {
			t.Errorf("%s: installed anyway", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
		if entries := dirEntries(t, dir); len(entries) != 0 {
			t.Errorf("%s: left behind %v", name, entries)
		}
	}
}

// The companions fetches refuse a redirect down to plain http, the
// asset download and the checksum list alike: the digest is only as
// trustworthy as the fetch that carried it.
func TestCompanionFetchesRefuseRedirectDowngrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("downgraded"))
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	body := []byte("downgraded")
	sum := sha256.Sum256(body)
	err := downloadCompanion(server.URL+"/start", filepath.Join(dir, "ocellus"),
		hex.EncodeToString(sum[:]), 0, 0o755)
	if err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Errorf("downloadCompanion err = %v, want the downgrade named", err)
	}
	if entries := dirEntries(t, dir); len(entries) != 0 {
		t.Errorf("left behind %v", entries)
	}
	if _, err := remoteDigest(server.URL+"/start", "ocellus"); err == nil ||
		!strings.Contains(err.Error(), "non-https") {
		t.Errorf("remoteDigest err = %v, want the downgrade named", err)
	}
}

// The checksum list is read whole or refused whole: an oversized body
// is an error, never a silently truncated prefix that might still
// parse, and a listed digest that is not a sha256 is refused by name.
func TestRemoteDigestRefusesOversizedAndMalformedLists(t *testing.T) {
	big := serveBytes(t, []byte(strings.Repeat("x", (1<<20)+1)))
	if _, err := remoteDigest(big, "ocellus"); err == nil ||
		!strings.Contains(err.Error(), "cap") {
		t.Errorf("oversized list err = %v, want the cap named", err)
	}
	malformed := serveBytes(t, []byte("not-a-digest  ./ocellus\n"))
	if _, err := remoteDigest(malformed, "ocellus"); err == nil ||
		!strings.Contains(err.Error(), "not a sha256") {
		t.Errorf("malformed list err = %v, want the digest refused", err)
	}
	body := []byte("companion bytes")
	sum := sha256.Sum256(body)
	good := serveBytes(t, []byte(hex.EncodeToString(sum[:])+"  ./ocellus\n"))
	digest, err := remoteDigest(good, "ocellus")
	if err != nil || digest != hex.EncodeToString(sum[:]) {
		t.Errorf("remoteDigest = %q, %v, want the listed digest", digest, err)
	}
}

// A PATH candidate under the temp dir, or group/world writable anywhere,
// is never trusted; an explicit location with tight modes is.
func TestTrustedCompanionFile(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "ocellus")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho ocellus 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if trustedCompanionFile(bin, false) {
		t.Error("temp-dir PATH candidate trusted")
	}
	if !trustedCompanionFile(bin, true) {
		t.Error("explicit location with tight modes refused")
	}
	if err := os.Chmod(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	if trustedCompanionFile(bin, true) {
		t.Error("world-writable companion trusted")
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if trustedCompanionFile(bin, true) {
		t.Error("companion in world-writable dir trusted")
	}
}

// A provisioned copy whose bytes no longer match the recorded digest is
// refused before it is ever executed.
func TestRecordedDigestMatches(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, "ocellus")
	body := []byte("companion bytes")
	if err := os.WriteFile(bin, body, 0o755); err != nil {
		t.Fatal(err)
	}
	if !recordedDigestMatches("ocellus", bin) {
		t.Error("no recorded digest should pass on the probe alone")
	}
	sum := sha256.Sum256(body)
	recordInstalledDigest("ocellus", hex.EncodeToString(sum[:]))
	if !recordedDigestMatches("ocellus", bin) {
		t.Error("matching digest refused")
	}
	if err := os.WriteFile(bin, []byte("swapped bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if recordedDigestMatches("ocellus", bin) {
		t.Error("swapped copy trusted")
	}
}

// Memrie is ranged: next-four memory needs 0.8.0, so an older copy
// on disk must not satisfy the resolver, and the next major line
// is not promised to this client.
func TestMemrieCompanionRange(t *testing.T) {
	var memrie companion
	for _, c := range companions {
		if c.name == "memrie" {
			memrie = c
		}
	}
	if memrie.floorVersion != "0.8.0" || memrie.ceilingVersion != "1.0.0" {
		t.Fatalf("memrie range = %s to %s, want 0.8.0 to 1.0.0", memrie.floorVersion, memrie.ceilingVersion)
	}
	for version, want := range map[string]bool{
		"0.7.0": false, "0.8.0": true, "0.9.3": true, "1.0.0": false, "": false,
	} {
		if got := versionInRange(version, memrie.floorVersion, memrie.ceilingVersion); got != want && version != "" {
			t.Errorf("versionInRange(%q) = %v, want %v", version, got, want)
		}
	}
	if got := companionVersionOf("memrie 0.8.0\n"); got != "0.8.0" {
		t.Errorf("companionVersionOf = %q, want 0.8.0", got)
	}
	if got := companionVersionOf("memrie dev build\n"); got != "" {
		t.Errorf("companionVersionOf = %q, want empty", got)
	}
}
