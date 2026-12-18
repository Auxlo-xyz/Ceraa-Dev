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

// The release to fetch. Pinned for the reason ripgrep's is: a tool that
// decides at runtime what to download is a tool that can be made to download
// something else. The per-asset size and digest in opentunnelAssets are pinned
// with it and move together: TLS and GitHub alone are not integrity for a
// binary that will carry tunnel traffic, so the downloaded bytes must be
// exactly the published ones.
const opentunnelVersion = "0.7.0"

const opentunnelRelease = "https://github.com/anomalyco/opentunnel/releases/download/v" + opentunnelVersion

// opentunnelBudget bounds the whole fetch. It runs when somebody asks for a
// tunnel rather than on the way to answering a message, and the caller has
// already said one is opening.
const opentunnelBudget = 2 * time.Minute

// maxOpentunnelBytes caps what is read out of the response and out of the
// archive. The published tarballs are under 4 MB; anything vastly larger is
// not what was asked for, and an unbounded reader is an unbounded allocation.
const maxOpentunnelBytes = 32 << 20

// opentunnelMu guards the resolved path. Only a working client is remembered:
// caching a failure would mean one unreachable release endpoint turns the
// tunnel off for the rest of the process, and asking again is the whole point
// of a command.
var (
	opentunnelMu   sync.Mutex
	opentunnelPath string
)

// EnsureOpentunnel returns the path of a tunnel client, and a line worth
// logging when there is one.
//
// The line is empty when the client was already available, because "found
// where you put it" is not news. It is filled in when a copy was fetched, so
// an operator can see why the first request took a while, and when the path
// is empty it carries the reason for the failure instead.
//
// The precedence is ripgrep's, for the same reasons:
//
//  1. Whatever is already on PATH wins, when it answers as opentunnel. A
//     package, a user's own build, a Homebrew install. Nothing here
//     overrides a working tool, and its version is the operator's choice.
//  2. Otherwise a copy this process placed in Ceraa's bin directory, trusted
//     only when it reports exactly the pinned version.
//  3. Otherwise download the pinned release and install it there.
//
// Deliberately not wired into startup provisioning. Fetching a client on
// every boot to serve a feature most processes never open would tax everybody
// for the few who share a tunnel. This runs the first time one is asked for,
// and the line it returns is the operator's receipt.
func EnsureOpentunnel() (string, string) {
	opentunnelMu.Lock()
	defer opentunnelMu.Unlock()
	if opentunnelPath != "" {
		return opentunnelPath, ""
	}
	path, note := ensureOpentunnel()
	if path != "" {
		opentunnelPath = path
	}
	return path, note
}

func ensureOpentunnel() (string, string) {
	if path, err := exec.LookPath("opentunnel"); err == nil && isOpentunnel(path) {
		return path, ""
	}
	local := filepath.Join(binDir(), "opentunnel")
	_, err := opentunnelAsset()
	if err != nil {
		// No pinned build for this platform, but an exact-version local copy
		// an operator placed there is still theirs to use.
		if opentunnelVersionMatches(local) {
			return local, ""
		}
		return "", fmt.Sprintf("could not provision opentunnel (%v); install it yourself or set CERAA_OPENTUNNEL", err)
	}
	if opentunnelVersionMatches(local) {
		return local, ""
	}
	if err := fetchOpentunnel(local); err != nil {
		return "", fmt.Sprintf("could not provision opentunnel (%v); install it yourself or set CERAA_OPENTUNNEL", err)
	}
	if !opentunnelVersionMatches(local) {
		return "", "the downloaded file is not opentunnel " + opentunnelVersion
	}
	return local, "provisioned opentunnel " + opentunnelVersion + " into " + filepath.Dir(local)
}

// LookupOpentunnel finds an already available client without downloading
// anything, for callers such as doctor that report state rather than change
// it. The second result says where the client was found, or why a copy that
// exists is not trusted, or that none is installed yet.
func LookupOpentunnel() (string, string) {
	opentunnelMu.Lock()
	cached := opentunnelPath
	opentunnelMu.Unlock()
	if cached != "" {
		return cached, "already resolved by this process"
	}
	if path, err := exec.LookPath("opentunnel"); err == nil && isOpentunnel(path) {
		return path, "found on PATH"
	}
	local := filepath.Join(binDir(), "opentunnel")
	if opentunnelVersionMatches(local) {
		return local, "provisioned copy in " + filepath.Dir(local)
	}
	if _, err := os.Stat(local); err == nil {
		return "", "a copy in " + filepath.Dir(local) + " does not report opentunnel " + opentunnelVersion + " and is not trusted"
	}
	return "", "not installed yet; it is provisioned on first tunnel start"
}

// opentunnelVersionMatches is the functional check with the pinned version
// asserted exactly, for copies this process provisioned or is about to trust.
// The looser isOpentunnel stays for a PATH copy, whose version is the
// operator's choice. The client prints "opentunnel 0.7.0" for --version.
func opentunnelVersionMatches(path string) bool {
	out, ok := opentunnelVersionOutput(path)
	return ok && out == "opentunnel "+opentunnelVersion
}

// isOpentunnel is a functional check rather than a file test, because a
// truncated download passes an existence check and then fails with an
// unexplained exit from a client nobody ran.
func isOpentunnel(path string) bool {
	out, ok := opentunnelVersionOutput(path)
	if !ok {
		return false
	}
	rest, found := strings.CutPrefix(out, "opentunnel ")
	return found && rest != "" && !strings.ContainsAny(rest, " \t")
}

func opentunnelVersionOutput(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = companionProbeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// opentunnelAssets pins every published asset this build may fetch, with the
// exact size and SHA256 from the v0.7.0 release. Version, size and digest
// move together; see the note on opentunnelVersion. Each tarball contains a
// single binary named opentunnel.
var opentunnelAssets = map[string]pinnedAsset{
	"linux/amd64":  {name: "opentunnel-linux-x64.tar.gz", size: 3144960, sha256: "d25186660cd4ea9817b873aae6702104add157ddc2894cb2e2b266d441d7cc90"},
	"linux/arm64":  {name: "opentunnel-linux-arm64.tar.gz", size: 2909350, sha256: "c689b775740166633172ce677eac42d933a01628fcd25e2f50c59bb6665cc670"},
	"darwin/amd64": {name: "opentunnel-darwin-x64.tar.gz", size: 2954912, sha256: "7b6e334baafee3719246649f00d2089ff6498af266c42a7cad8e1fdf41735229"},
	"darwin/arm64": {name: "opentunnel-darwin-arm64.tar.gz", size: 2747424, sha256: "31035188ef6e45f5e4387ae41f4e662efc1687c36f10450eb72ae2658075698b"},
}

// opentunnelTarget maps this build to a published asset.
func opentunnelTarget() (string, error) {
	asset, err := opentunnelAsset()
	return asset.name, err
}

func opentunnelAsset() (pinnedAsset, error) {
	return opentunnelAssetFor(runtime.GOOS, runtime.GOARCH)
}

// opentunnelTargetFor takes the platform as arguments so the whole table can
// be checked rather than only the machine the tests happen to run on.
//
// Upstream publishes Linux and macOS on x64 and arm64 only. Windows and the
// smaller Linux arches are left out deliberately, matching ripgrep: nothing
// else in this tree installs one, and a near neighbour with the wrong
// instruction set is not a fallback.
func opentunnelTargetFor(goos, goarch string) (string, error) {
	asset, err := opentunnelAssetFor(goos, goarch)
	return asset.name, err
}

func opentunnelAssetFor(goos, goarch string) (pinnedAsset, error) {
	asset, ok := opentunnelAssets[goos+"/"+goarch]
	if !ok {
		return pinnedAsset{}, fmt.Errorf("no published opentunnel build for %s/%s", goos, goarch)
	}
	return asset, nil
}

// fetchOpentunnel downloads the pinned release into dest, verifying the exact
// size and digest before anything is installed or executed.
func fetchOpentunnel(dest string) error {
	asset, err := opentunnelAsset()
	if err != nil {
		return err
	}
	return fetchOpentunnelFrom(dest, opentunnelRelease+"/"+asset.name, asset)
}

// fetchOpentunnelFrom is fetchOpentunnel with the source named, so a test can
// serve fixture bytes and pin their digest instead of the release's.
//
// The download lands in an unpredictable temporary file beside the
// destination, mode 0600, and the one binary inside the verified tarball is
// renamed into place only after the digest checks out. A transfer interrupted
// halfway therefore leaves nothing at the path the next attempt trusts.
func fetchOpentunnelFrom(dest, url string, asset pinnedAsset) error {
	ctx, cancel := context.WithTimeout(context.Background(), opentunnelBudget)
	defer cancel()
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	partial, err := downloadPinned(ctx, url, asset, maxOpentunnelBytes, dir)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	return extractOneBinary(partial, "opentunnel", dest, maxOpentunnelBytes)
}
