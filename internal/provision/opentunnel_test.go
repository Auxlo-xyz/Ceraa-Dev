package provision

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The table may only name assets upstream actually publishes, and may only
// omit ones it cannot supply. Pinned offline so a drift is a test failure
// rather than a 404 on a user's machine at their first attempt to share a
// tunnel.
func TestTheOpentunnelPlatformMapMatchesThePublishedAssets(t *testing.T) {
	published := []string{
		"opentunnel-darwin-arm64.tar.gz", "opentunnel-darwin-x64.tar.gz",
		"opentunnel-linux-arm64.tar.gz", "opentunnel-linux-x64.tar.gz",
	}
	wanted := map[string]string{
		"linux/amd64":  "opentunnel-linux-x64.tar.gz",
		"linux/arm64":  "opentunnel-linux-arm64.tar.gz",
		"darwin/amd64": "opentunnel-darwin-x64.tar.gz",
		"darwin/arm64": "opentunnel-darwin-arm64.tar.gz",
	}
	known := make(map[string]bool, len(published))
	for _, asset := range published {
		known[asset] = true
	}
	for platform, asset := range wanted {
		fields := strings.SplitN(platform, "/", 2)
		got, err := opentunnelTargetFor(fields[0], fields[1])
		if err != nil {
			t.Errorf("%s: %v", platform, err)
			continue
		}
		if got != asset {
			t.Errorf("%s maps to %q, want %q", platform, got, asset)
		}
		if !known[got] {
			t.Errorf("%s maps to %q, which opentunnel does not publish", platform, got)
		}
	}
	if _, err := opentunnelTarget(); err != nil {
		t.Errorf("this platform cannot be provisioned: %v", err)
	}
	// No Windows or smaller-arch asset is mapped, so a future edit that adds
	// one should be a considered one rather than a side effect of the table
	// growing.
	if _, err := opentunnelTargetFor("windows", "amd64"); err == nil {
		t.Error("windows/amd64 maps to an asset; nothing else in this tree installs one")
	}
	if _, err := opentunnelTargetFor("linux", "386"); err == nil {
		t.Error("linux/386 maps to an asset; opentunnel does not publish one")
	}
	if _, err := opentunnelTargetFor("linux", "s390x"); err == nil {
		t.Error("linux/s390x maps to an asset; opentunnel does not publish one")
	}
}

// The version is pinned. A tool that decides at runtime what to download is a
// tool that can be made to download something else.
func TestTheOpentunnelReleaseIsPinned(t *testing.T) {
	if !strings.Contains(opentunnelRelease, "v"+opentunnelVersion) {
		t.Errorf("release base %q does not pin a version", opentunnelRelease)
	}
	if strings.Contains(opentunnelRelease, "latest") {
		t.Error("the release base follows latest, so the fetched artefact is not reproducible")
	}
	if !strings.Contains(opentunnelRelease, "/releases/download/") {
		t.Errorf("release base %q is not a release download path", opentunnelRelease)
	}
}

// A functional check, not a file test: a truncated download passes an
// existence check and then fails with an unexplained exit from a client
// nobody ran.
func TestIsOpentunnelRejectsSomethingThatIsNotOpentunnel(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "opentunnel")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho not really\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if isOpentunnel(fake) {
		t.Error("a script that is not opentunnel passed the check")
	}
	if isOpentunnel(filepath.Join(dir, "absent")) {
		t.Error("a missing file passed the check")
	}
	if isOpentunnel("") {
		t.Error("an empty path passed the check")
	}
}

// Whatever is already on PATH wins, and nothing is fetched for it. This is
// the branch an operator with their own install lands on, at whatever version
// they chose.
func TestEnsureOpentunnelUsesWhatIsOnPath(t *testing.T) {
	dir := t.TempDir()
	writeFakeOpentunnel(t, filepath.Join(dir, "opentunnel"), "9.9.9")
	t.Setenv("PATH", dir)
	t.Setenv("CERAA_HOME", t.TempDir())
	resetOpentunnelForTest()
	defer resetOpentunnelForTest()

	path, note := EnsureOpentunnel()
	if want := filepath.Join(dir, "opentunnel"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if note != "" {
		t.Errorf("note = %q, want empty when the client was already available", note)
	}
}

// The copy in the data directory is trusted only on an exact version match.
// A local file that merely answers --version, an older provision or a swapped
// binary, is re-fetched rather than trusted.
func TestEnsureOpentunnelDoesNotTrustAnUnpinnedLocalCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	t.Setenv("PATH", "/nonexistent-for-this-test")
	local := filepath.Join(home, "bin", "opentunnel")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpentunnel(t, local, "0.6.0")
	resetOpentunnelForTest()
	defer resetOpentunnelForTest()

	previous := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("not found")),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	path, note := EnsureOpentunnel()
	if path != "" {
		t.Errorf("path = %q, want empty: the unpinned local copy was trusted", path)
	}
	if !strings.Contains(note, "CERAA_OPENTUNNEL") {
		t.Errorf("note = %q, want the fetch failure explained", note)
	}
}

// An exact-version local copy is used as it stands, so a restart does not
// fetch again.
func TestEnsureOpentunnelTrustsAnExactLocalCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	t.Setenv("PATH", "/nonexistent-for-this-test")
	local := filepath.Join(home, "bin", "opentunnel")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpentunnel(t, local, opentunnelVersion)
	resetOpentunnelForTest()
	defer resetOpentunnelForTest()

	path, note := EnsureOpentunnel()
	if path != local || note != "" {
		t.Errorf("EnsureOpentunnel() = (%q, %q), want (%q, empty)", path, note, local)
	}
}

// Lookup is the non-downloading read doctor uses: it finds what is there and
// says so when nothing is, without fetching.
func TestLookupOpentunnelDoesNotDownload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	t.Setenv("PATH", "/nonexistent-for-this-test")
	resetOpentunnelForTest()
	defer resetOpentunnelForTest()

	path, note := LookupOpentunnel()
	if path != "" {
		t.Errorf("path = %q, want empty when nothing is installed", path)
	}
	if !strings.Contains(note, "not installed") {
		t.Errorf("note = %q, want it to say nothing is installed yet", note)
	}
	if _, err := os.Stat(filepath.Join(home, "bin", "opentunnel")); !os.IsNotExist(err) {
		t.Errorf("lookup left a binary behind: %v", err)
	}

	local := filepath.Join(home, "bin", "opentunnel")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeOpentunnel(t, local, opentunnelVersion)
	if path, _ := LookupOpentunnel(); path != local {
		t.Errorf("path = %q, want the exact-version local copy %q", path, local)
	}
}

// Only a working client is remembered. Caching a failure would mean one
// unreachable endpoint turns the command off for the rest of the process, and
// asking again is the whole point of a command.
func TestAFailedOpentunnelFetchIsNotRemembered(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("PATH", "/nonexistent-for-this-test")
	resetOpentunnelForTest()
	defer resetOpentunnelForTest()

	previous := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader("not found")),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

	_, note := EnsureOpentunnel()
	if note == "" {
		t.Fatal("a refused fetch reported no reason")
	}
	if !strings.Contains(note, "CERAA_OPENTUNNEL") {
		t.Errorf("note = %q, want it to name the setting that fills the gap", note)
	}
	if _, note := EnsureOpentunnel(); note == "" {
		t.Error("the failure was remembered, so asking again did not retry")
	}
}

// Proves provisioning works end to end, against the real release, rather than
// only compiling. Gated: it is a network test.
func TestLiveProvisionOpentunnel(t *testing.T) {
	if os.Getenv("CERAA_LIVE_PROVISION") != "1" {
		t.Skip("set CERAA_LIVE_PROVISION=1; fetches the pinned release")
	}
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	t.Setenv("PATH", "/nonexistent-for-this-test")
	resetOpentunnelForTest()
	defer resetOpentunnelForTest()

	start := time.Now()
	path, note := EnsureOpentunnel()
	t.Logf("EnsureOpentunnel() = %q in %s (%s)", path, time.Since(start).Round(time.Millisecond), note)
	if path == "" {
		t.Fatal("provisioning failed: " + note)
	}
	if !strings.HasPrefix(path, home) {
		t.Errorf("installed at %q, outside CERAA_HOME %q", path, home)
	}
	out, err := exec.Command(path, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("provisioned binary does not run: %v (%s)", err, out)
	}
	if strings.TrimSpace(string(out)) != "opentunnel "+opentunnelVersion {
		t.Errorf("provisioned %q, want the pinned %s", strings.TrimSpace(string(out)), opentunnelVersion)
	}
	if second, note := EnsureOpentunnel(); second != path || note != "" {
		t.Errorf("second call = (%q, %q), want the same path and no note", second, note)
	}
}

func TestOpentunnelIsProvisionableOnThisPlatform(t *testing.T) {
	asset, err := opentunnelTarget()
	if err != nil {
		t.Skip(err.Error())
	}
	if !strings.HasSuffix(asset, ".tar.gz") {
		t.Errorf("asset = %q, want the tarball upstream publishes", asset)
	}
	if runtime.GOOS == "linux" && !strings.Contains(asset, "linux") {
		t.Errorf("linux asset = %q", asset)
	}
	if runtime.GOOS == "darwin" && !strings.Contains(asset, "darwin") {
		t.Errorf("darwin asset = %q", asset)
	}
}

// writeFakeOpentunnel installs something that answers the functional check at
// the given version, in the exact form the real client prints.
func writeFakeOpentunnel(t *testing.T, path, version string) {
	t.Helper()
	script := "#!/bin/sh\necho 'opentunnel " + version + "'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// resetOpentunnelForTest clears the cache between tests, since only a working
// client is remembered and each test sets up its own.
func resetOpentunnelForTest() {
	opentunnelMu.Lock()
	opentunnelPath = ""
	opentunnelMu.Unlock()
}

// roundTripFunc lets a test answer HTTP without a socket.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}
