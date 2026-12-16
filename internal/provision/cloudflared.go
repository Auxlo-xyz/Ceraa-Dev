package provision

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The release to fetch. Pinned for the reason ripgrep's is: a tool that decides
// at runtime what to download is a tool that can be made to download something
// else, and at this size that something is large. The per-asset size and
// digest in cloudflaredAssets are pinned with it and move together: TLS and
// GitHub alone are not integrity for a 40 MB binary that will carry tunnel
// traffic, so the downloaded bytes must be exactly the published ones.
const cloudflaredVersion = "2026.9.3"

const cloudflaredRelease = "https://github.com/cloudflare/cloudflared/releases/download/" + cloudflaredVersion

// cloudflaredBudget bounds the whole fetch. Longer than ripgrep's because the
// artefact is an order of magnitude larger, and safe to be longer: this runs
// when somebody asks for a tunnel rather than on the way to answering a
// message, and the caller has already said one is opening.
const cloudflaredBudget = 3 * time.Minute

// maxCloudflaredBytes caps what is read out of the response. The published
// binary is under 40 MB and its archive is a third of that; anything vastly
// larger is not what was asked for, and an unbounded reader is an unbounded
// allocation.
const maxCloudflaredBytes = 96 << 20

// cloudflaredMu guards the resolved path. Only a working client is remembered:
// caching a failure would mean one unreachable release endpoint turns /web off
// for the rest of the process, and asking again is the whole point of a command.
var (
	cloudflaredMu   sync.Mutex
	cloudflaredPath string
)

// EnsureCloudflared returns the path of a tunnel client, and a line worth
// logging when there is one.
//
// The line is empty when the client was already available, because "found where
// you put it" is not news. It is filled in when a copy was fetched, so an
// operator can see why the first request took a while, and when the path is
// empty it carries the reason for the failure instead.
//
// The precedence is ripgrep's, for the same reasons:
//
//  1. Whatever is already on PATH wins. A package, a user's own build, a
//     Homebrew install. Nothing here overrides a working tool.
//  2. Otherwise a copy this process placed in Ceraa's bin directory, which is
//     the same one ripgrep uses, so uninstalling is deleting one folder.
//  3. Otherwise download the pinned release and install it there.
//
// Deliberately not wired into Report, which runs at startup for ripgrep. The
// difference is size and frequency: fetching tens of megabytes on every boot to
// serve a feature most processes never open would tax everybody for the few who
// share a tunnel. This runs the first time one is asked for, and the line it
// returns is the operator's receipt.
func EnsureCloudflared() (string, string) {
	cloudflaredMu.Lock()
	defer cloudflaredMu.Unlock()
	if cloudflaredPath != "" {
		return cloudflaredPath, ""
	}
	path, note := ensureCloudflared()
	if path != "" {
		cloudflaredPath = path
	}
	return path, note
}

func ensureCloudflared() (string, string) {
	if path, err := exec.LookPath("cloudflared"); err == nil && isCloudflared(path) {
		return path, ""
	}
	local := filepath.Join(binDir(), "cloudflared")
	asset, err := cloudflaredAsset()
	if err != nil {
		// No pinned build for this platform, but a working local copy an
		// operator placed there is still theirs to use.
		if isCloudflared(local) {
			return local, ""
		}
		return "", fmt.Sprintf("could not provision cloudflared (%v); install it yourself or set CERAA_CLOUDFLARED", err)
	}
	if localCloudflaredTrusted(local, asset) {
		return local, ""
	}
	if err := fetchCloudflared(local); err != nil {
		return "", fmt.Sprintf("could not provision cloudflared (%v); install it yourself or set CERAA_CLOUDFLARED", err)
	}
	if !cloudflaredVersionMatches(local) {
		return "", "the downloaded file is not cloudflared " + cloudflaredVersion
	}
	return local, "provisioned cloudflared " + cloudflaredVersion + " into " + filepath.Dir(local)
}

// localCloudflaredTrusted decides whether the copy already in the bin
// directory may be used without fetching. A copy from an older provision,
// or one that was swapped or truncated on disk, must not be trusted merely
// for existing and answering: on Linux the installed file is the pinned
// artefact itself, so its size and digest are checked directly. On macOS
// the pin covers the archive rather than the extracted binary, so the
// version assertion is what stands in for it there.
func localCloudflaredTrusted(path string, asset pinnedAsset) bool {
	if !strings.HasSuffix(asset.name, ".tgz") && !fileMatchesPinned(path, asset) {
		return false
	}
	return cloudflaredVersionMatches(path)
}

// cloudflaredVersionMatches is the functional check with the pinned version
// asserted, for copies this process provisioned or is about to trust. The
// looser isCloudflared stays for a PATH copy, whose version is the
// operator's choice.
func cloudflaredVersionMatches(path string) bool {
	if path == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	return err == nil && strings.Contains(string(out), "cloudflared") &&
		strings.Contains(string(out), cloudflaredVersion)
}

// isCloudflared is a functional check rather than a file test, because a
// truncated 38 MB download passes an existence check and then fails with an
// unexplained exit from a client nobody ran.
func isCloudflared(path string) bool {
	if path == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	return err == nil && strings.Contains(string(out), "cloudflared")
}

// cloudflaredAssets pins every published asset this build may fetch, with
// the exact size and SHA256 from the 2026.9.3 release. Version, size and
// digest move together; see the note on cloudflaredVersion.
var cloudflaredAssets = map[string]pinnedAsset{
	"linux/amd64":  {name: "cloudflared-linux-amd64", size: 40122749, sha256: "77e26d8d900e0b8469f416239d14b5f296525fdf79fee6f511ef55609e3fbac2"},
	"linux/arm64":  {name: "cloudflared-linux-arm64", size: 37685657, sha256: "aaeb2d7d0da3614634c7e03ab13487a1522c2e79165ed2929cfe23d5e95b326d"},
	"linux/386":    {name: "cloudflared-linux-386", size: 37419453, sha256: "d6b2f917e2e78b3e3afba760af726e51751d10c2fcad4a2fb2a69feb4bd47421"},
	"linux/arm":    {name: "cloudflared-linux-arm", size: 36573408, sha256: "967dc371a3fedbf09e881c13ee7ba317155ebc336cbd4afb756b46fc6785e5af"},
	"darwin/amd64": {name: "cloudflared-darwin-amd64.tgz", size: 21740193, sha256: "d1155d0837487f261183b15c1eab6c4ebcad9dc49b94675f1524c3564cea3977"},
	"darwin/arm64": {name: "cloudflared-darwin-arm64.tgz", size: 19784166, sha256: "587c2cfb1c230fe36c7fa7727da78be459dae028cabe8c001291999350f07095"},
}

// cloudflaredTarget maps this build to a published asset.
func cloudflaredTarget() (string, error) {
	asset, err := cloudflaredAsset()
	return asset.name, err
}

func cloudflaredAsset() (pinnedAsset, error) {
	return cloudflaredAssetFor(runtime.GOOS, runtime.GOARCH)
}

// cloudflaredTargetFor takes the platform as arguments so the whole table can
// be checked rather than only the machine the tests happen to run on.
//
// Linux ships the binary unarchived while macOS ships a tarball, so the two
// families are fetched differently rather than forced through one archive path
// that exists for only one of them. Windows has a published asset and is left
// out deliberately, matching ripgrep: nothing else in this tree installs one.
func cloudflaredTargetFor(goos, goarch string) (string, error) {
	asset, err := cloudflaredAssetFor(goos, goarch)
	return asset.name, err
}

func cloudflaredAssetFor(goos, goarch string) (pinnedAsset, error) {
	asset, ok := cloudflaredAssets[goos+"/"+goarch]
	if !ok {
		return pinnedAsset{}, fmt.Errorf("no published cloudflared build for %s/%s", goos, goarch)
	}
	return asset, nil
}

// fetchCloudflared downloads the pinned release into dest, verifying the
// exact size and digest before anything is installed or executed.
func fetchCloudflared(dest string) error {
	asset, err := cloudflaredAsset()
	if err != nil {
		return err
	}
	return fetchCloudflaredFrom(dest, cloudflaredRelease+"/"+asset.name, asset)
}

// fetchCloudflaredFrom is fetchCloudflared with the source named, so a test
// can serve fixture bytes and pin their digest instead of the release's.
//
// The download lands in an unpredictable temporary file beside the
// destination, mode 0600, and is renamed into place only after the digest
// checks out. A 38 MB transfer interrupted halfway therefore leaves nothing
// at the path the next attempt trusts.
func fetchCloudflaredFrom(dest, url string, asset pinnedAsset) error {
	ctx, cancel := context.WithTimeout(context.Background(), cloudflaredBudget)
	defer cancel()
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	partial, err := downloadPinned(ctx, url, asset, maxCloudflaredBytes, dir)
	if err != nil {
		return err
	}
	if strings.HasSuffix(asset.name, ".tgz") {
		defer os.Remove(partial)
		return extractOneBinary(partial, "cloudflared", dest, maxCloudflaredBytes)
	}
	return installVerified(partial, dest)
}
