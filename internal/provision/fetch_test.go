package provision

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixtureAsset pins the given bytes the way the release tables pin theirs,
// so a test server can stand in for the release.
func fixtureAsset(name string, body []byte) pinnedAsset {
	sum := sha256.Sum256(body)
	return pinnedAsset{name: name, size: int64(len(body)), sha256: hex.EncodeToString(sum[:])}
}

func serveBytes(t *testing.T, body []byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// fixtureTarball wraps one entry in a tar.gz the way a release tarball does,
// so the extraction path is exercised rather than bypassed.
func fixtureTarball(t *testing.T, entry string, body []byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: entry, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg,
	}); err != nil {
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
	return archive.Bytes()
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// The digest is the integrity check, so a body that is the right size and
// the wrong bytes must be refused, named, and leave nothing behind.
func TestDigestMismatchIsRejectedAndCleaned(t *testing.T) {
	good := []byte("the real binary")
	bad := []byte("the fake binary")
	if len(good) != len(bad) {
		t.Fatal("fixture sizes differ, so size alone would catch it")
	}
	dir := t.TempDir()
	dest := filepath.Join(dir, "opentunnel")
	err := fetchOpentunnelFrom(dest, serveBytes(t, bad), fixtureAsset("opentunnel-linux-x64.tar.gz", good))
	if err == nil {
		t.Fatal("a digest mismatch was installed")
	}
	if !strings.Contains(err.Error(), "digest mismatch") {
		t.Errorf("err = %v, want it to name the digest mismatch", err)
	}
	if entries := dirEntries(t, dir); len(entries) != 0 {
		t.Errorf("left behind %v, want the partial cleaned up", entries)
	}
}

// Oversized and truncated bodies are errors, never a silently cut file
// renamed into place.
func TestOversizedAndTruncatedDownloadsAreRejected(t *testing.T) {
	body := []byte("exactly these bytes")
	asset := fixtureAsset("opentunnel-linux-x64.tar.gz", body)
	for name, served := range map[string][]byte{
		"oversized": append(append([]byte{}, body...), '!'),
		"truncated": body[:len(body)-1],
	} {
		dir := t.TempDir()
		dest := filepath.Join(dir, "opentunnel")
		err := fetchOpentunnelFrom(dest, serveBytes(t, served), asset)
		if err == nil {
			t.Errorf("%s: installed anyway", name)
			continue
		}
		if entries := dirEntries(t, dir); len(entries) != 0 {
			t.Errorf("%s: left behind %v", name, entries)
		}
	}
}

// A redirect that steps down to plain http is refused, even though
// redirects themselves are legitimate on the way to signed storage.
func TestRedirectDowngradeIsRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("downgraded"))
	}))
	t.Cleanup(server.Close)

	body := []byte("downgraded")
	dir := t.TempDir()
	err := fetchOpentunnelFrom(filepath.Join(dir, "opentunnel"),
		server.URL+"/start", fixtureAsset("opentunnel-linux-x64.tar.gz", body))
	if err == nil {
		t.Fatal("a redirect to http was followed")
	}
	if !strings.Contains(err.Error(), "non-https") {
		t.Errorf("err = %v, want the downgrade named", err)
	}
}

// The happy path: correct bytes install, executable, with no temporary
// files left beside the destination.
func TestCorrectDigestInstallsOpentunnel(t *testing.T) {
	script := []byte("#!/bin/sh\necho 'opentunnel " + opentunnelVersion + "'\n")
	archive := fixtureTarball(t, "opentunnel", script)
	dir := t.TempDir()
	dest := filepath.Join(dir, "opentunnel")
	if err := fetchOpentunnelFrom(dest, serveBytes(t, archive), fixtureAsset("opentunnel-linux-x64.tar.gz", archive)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755 after verification", info.Mode().Perm())
	}
	if !opentunnelVersionMatches(dest) {
		t.Error("the installed fixture does not pass the version assertion")
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "opentunnel" {
		t.Errorf("entries = %v, want only the installed binary", entries)
	}
}

// The version assertion is pinned and exact, not cosmetic: an opentunnel of
// some other version does not pass for a copy this process provisioned.
func TestOpentunnelVersionAssertionRejectsAnotherVersion(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "opentunnel")
	script := "#!/bin/sh\necho 'opentunnel 0.6.0'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if !isOpentunnel(fake) {
		t.Error("the loose PATH check should accept any working opentunnel")
	}
	if opentunnelVersionMatches(fake) {
		t.Error("another version passed the pinned assertion")
	}
}

// Ripgrep's archive is verified before extraction, and the binary inside
// installs executable.
func TestCorrectDigestInstallsRipgrep(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	script := []byte("#!/bin/sh\necho 'ripgrep 14.1.1'\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "ripgrep-14.1.1-x86_64-unknown-linux-musl/rg",
		Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(script); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	asset := fixtureAsset("ripgrep-14.1.1-x86_64-unknown-linux-musl.tar.gz", archive.Bytes())
	if err := downloadFrom(serveBytes(t, archive.Bytes()), asset, dir); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "rg")
	if !isRipgrep(local) {
		t.Error("the installed fixture is not a working ripgrep")
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "rg" {
		t.Errorf("entries = %v, want only the installed binary", entries)
	}
}

// Every target in both tables carries a size and a digest, and the known
// hole stays a hole: ripgrep 14.1.1 publishes no linux/386 asset, so the
// table must not name one.
func TestProvisionTablesAreComplete(t *testing.T) {
	for platform, asset := range opentunnelAssets {
		if asset.name == "" || asset.size <= 0 || len(asset.sha256) != 64 {
			t.Errorf("opentunnel %s is incompletely pinned: %+v", platform, asset)
		}
	}
	for platform, asset := range ripgrepAssets {
		if asset.name == "" || asset.size <= 0 || len(asset.sha256) != 64 {
			t.Errorf("ripgrep %s is incompletely pinned: %+v", platform, asset)
		}
		if !strings.Contains(asset.name, ripgrepVersion) {
			t.Errorf("ripgrep %s asset %q does not carry the pinned version", platform, asset.name)
		}
	}
	if _, err := releaseAssetFor("linux", "386"); err == nil {
		t.Error("linux/386 maps to a ripgrep asset; 14.1.1 publishes none")
	}
}

// Same-source checksums mean the host choice is the trust choice: only
// GitHub and its signed storage may serve provisioning bytes.
func TestAssetHostAllowlist(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/EmperorMK/ocellus/releases/download/v1/ocellus-linux-amd64",
		"https://objects.githubusercontent.com/github-production-release-asset/x",
		"https://raw.githubusercontent.com/EmperorMK/Ceraa-Dev/dist/libfaze_cdylib.so",
		"http://127.0.0.1:8080/asset",
	} {
		if !assetHostAllowed(raw) {
			t.Errorf("%s refused", raw)
		}
	}
	for _, raw := range []string{
		"https://attacker.example/ocellus-linux-amd64",
		"https://github.com.attacker.example/x",
		"http://github.com/x",
		"https://user:pass@github.com/x",
	} {
		if assetHostAllowed(raw) {
			t.Errorf("%s allowed", raw)
		}
	}
}

// A candidate probe must not inherit the daemon's credentials.
func TestCompanionProbeEnvIsScrubbed(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "bot-token-value")
	t.Setenv("OPENAI_API_KEY", "provider-key-value")
	for _, entry := range companionProbeEnv() {
		if strings.Contains(entry, "bot-token-value") || strings.Contains(entry, "provider-key-value") {
			t.Fatalf("probe env carries a credential: %s", entry)
		}
	}
}
