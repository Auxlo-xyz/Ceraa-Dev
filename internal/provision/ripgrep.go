// Package provision makes a small set of external tools available to the agent,
// user-locally, without root and without touching system directories.
package provision

import (
	"ceraa/internal/envs"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The release to fetch. Pinned rather than "latest", because a tool that decides
// at runtime what to download is a tool that can be made to download something
// else, and a provisioning step should not have that property. The per-asset
// size and digest in ripgrepAssets are pinned with it and move together, so
// the archive bytes must be exactly the published ones before anything is
// extracted or executed.
const ripgrepVersion = "14.1.1"

const releaseBase = "https://github.com/BurntSushi/ripgrep/releases/download/" + ripgrepVersion

// downloadBudget bounds the whole fetch. Provisioning happens on the way to
// answering, so a slow or hanging mirror must not become a slow or hanging
// start. Failing here costs a slower search, which the prompt already handles.
const downloadBudget = 90 * time.Second

// maxArchiveBytes caps what is read out of the response. A tarball for this tool
// is a couple of megabytes; anything vastly larger is not what was asked for, and
// an unbounded reader is an unbounded allocation.
const maxArchiveBytes = 64 << 20

var (
	once      sync.Once
	available bool
	reason    string
)

// EnsureRipgrep makes ripgrep reachable and reports whether it is.
//
// Precedence, and the order is the design:
//
//  1. Whatever is already on PATH wins. A distribution's package, a user's own
//     build, a Homebrew install. Nothing here overrides a working tool.
//  2. Otherwise a copy this process placed under Ceraa's data directory, which
//     makes it survive a restart without a second download.
//  3. Otherwise download the pinned release and install it there.
//
// It is deliberately user-local. Installing into a system package directory
// needs root, fights the distribution's own package, and is the kind of thing
// that should be a user's decision rather than a side effect of starting an
// agent. Everything lands under one directory that a user can delete to
// uninstall, and nothing outside Ceraa's own data directory is ever written.
//
// Runs once per process. Concurrent callers block on the first call rather than
// racing two downloads into the same path.
func EnsureRipgrep() bool {
	once.Do(func() { available, reason = ensure() })
	return available
}

// ProvisionReason explains the last outcome, for a log line. Empty when
// ripgrep was found without any provisioning.
func ProvisionReason() string {
	once.Do(func() { available, reason = ensure() })
	return reason
}

// Report writes one line per process describing what provisioning did, and is
// called from service startup.
//
// It exists because a silent step is an unowned one. Provisioning was originally
// reached from a package init, so it ran at startup and nobody could see it: not
// in the log, not in the sequence, and impossible to tell from outside whether a
// machine had been provisioned or already had the tool. A step that changes what
// is on disk owes the operator a line saying so.
//
// Success is reported as plainly as failure. "Already present" and "installed
// now" are different facts and an operator debugging a slow start needs to tell
// them apart.
func Report(w io.Writer) {
	ok := EnsureRipgrep()
	note := ProvisionReason()
	if ok && note == "" {
		fmt.Fprintf(w, "ceraa: ripgrep ready\n")
		return
	}
	if ok {
		fmt.Fprintf(w, "ceraa: ripgrep ready (%s)\n", note)
		return
	}
	fmt.Fprintf(w, "ceraa: ripgrep NOT available: %s\n"+
		"        the prompt names rg, so searches will fail until it is installed.\n"+
		"        On Debian or Ubuntu: apt-get install ripgrep\n", note)
}

func ensure() (bool, string) {
	if path, err := exec.LookPath("rg"); err == nil {
		return true, "found on PATH at " + path
	}
	dir := binDir()
	local := filepath.Join(dir, "rg")
	if isRipgrep(local) {
		addToPath(dir)
		return true, "using the copy in " + dir
	}
	if _, err := releaseAsset(); err != nil {
		return false, err.Error()
	}
	if err := download(dir); err != nil {
		// Not fatal and not noisy. The prompt names grep instead, which is
		// slower and works. An agent that refuses to start because a search
		// tool could not be fetched is worse than one that searches more slowly.
		return false, fmt.Sprintf("could not provision ripgrep (%v); falling back to grep", err)
	}
	if !isRipgrep(local) {
		return false, "the downloaded file is not a working ripgrep; falling back to grep"
	}
	addToPath(dir)
	return true, "provisioned ripgrep " + ripgrepVersion + " into " + dir
}

// binDir keeps provisioned tools with the rest of Ceraa's data, so uninstalling
// is deleting one directory and the footprint is visible rather than scattered.
func binDir() string {
	dir := filepath.Join(dataDir(), "bin")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func dataDir() string {
	if override := envs.Raw("CERAA_HOME"); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	return filepath.Join(home, ".config", "ceraa")
}

// isRipgrep is a functional check rather than a file test: a truncated download
// and a wrong binary both pass an existence check, and the failure would then be
// a confusing "rg: not found" from inside a shell much later.
func isRipgrep(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = companionProbeEnv()
	out, err := cmd.CombinedOutput()
	return err == nil && strings.Contains(string(out), "ripgrep")
}

// addToPath puts the provisioned directory ahead of PATH, so a later shell
// resolves rg to this copy.
//
// The process environment rather than a per-call environment, because the shell
// tool runs `bash -c` and inherits it, and doing it once at startup is cheaper
// and less surprising than threading it through every call site.
func addToPath(dir string) {
	current := envs.Raw("PATH")
	if current == "" {
		_ = envs.SetRaw("PATH", dir)
		return
	}
	for _, entry := range filepath.SplitList(current) {
		if entry == dir {
			return
		}
	}
	_ = envs.SetRaw("PATH", dir+string(os.PathListSeparator)+current)
}

// ripgrepAssets pins every published asset this build may fetch, with the
// exact size and SHA256 of the 14.1.1 tarballs. Version, size and digest
// move together; see the note on ripgrepVersion.
//
// musl is chosen deliberately for Linux amd64: it is a static build, so it
// runs on a distribution with a different libc, which is the same reason
// the Go binary is built with CGO disabled.
//
// linux/386 is absent on purpose: 14.1.1 publishes no i686 musl asset, and
// the table previously named one anyway, which would have 404ed at a user's
// first search. An honest error beats a broken URL.
var ripgrepAssets = map[string]pinnedAsset{
	"linux/amd64":  {name: "ripgrep-" + ripgrepVersion + "-x86_64-unknown-linux-musl.tar.gz", size: 2566310, sha256: "4cf9f2741e6c465ffdb7c26f38056a59e2a2544b51f7cc128ef28337eeae4d8e"},
	"linux/arm64":  {name: "ripgrep-" + ripgrepVersion + "-aarch64-unknown-linux-gnu.tar.gz", size: 2047405, sha256: "c827481c4ff4ea10c9dc7a4022c8de5db34a5737cb74484d62eb94a95841ab2f"},
	"linux/arm":    {name: "ripgrep-" + ripgrepVersion + "-armv7-unknown-linux-gnueabihf.tar.gz", size: 2039117, sha256: "06ee65ce9c63ebfb37f199d09783ebbdf6548f82d2fe127551a4b37d52447cb5"},
	"darwin/amd64": {name: "ripgrep-" + ripgrepVersion + "-x86_64-apple-darwin.tar.gz", size: 2082672, sha256: "fc87e78f7cb3fea12d69072e7ef3b21509754717b746368fd40d88963630e2b3"},
	"darwin/arm64": {name: "ripgrep-" + ripgrepVersion + "-aarch64-apple-darwin.tar.gz", size: 1787248, sha256: "24ad76777745fbff131c8fbc466742b011f925bfa4fffa2ded6def23b5b937be"},
}

// releaseTarget maps this build to a published ripgrep asset.
func releaseTarget() (string, error) {
	asset, err := releaseAsset()
	return asset.name, err
}

func releaseAsset() (pinnedAsset, error) {
	return releaseAssetFor(runtime.GOOS, runtime.GOARCH)
}

func releaseAssetFor(goos, goarch string) (pinnedAsset, error) {
	asset, ok := ripgrepAssets[goos+"/"+goarch]
	if !ok {
		return pinnedAsset{}, fmt.Errorf("no published ripgrep build for %s/%s in %s; install ripgrep yourself", goos, goarch, ripgrepVersion)
	}
	return asset, nil
}

// download fetches the pinned release and installs the single binary it
// contains, verifying the archive's exact size and digest before extraction.
func download(dir string) error {
	asset, err := releaseAsset()
	if err != nil {
		return err
	}
	return downloadFrom(releaseBase+"/"+asset.name, asset, dir)
}

// downloadFrom is download with the source named, so a test can serve
// fixture bytes and pin their digest instead of the release's.
//
// The archive lands in an unpredictable temporary file, mode 0600, and the
// binary is extracted to another beside its destination and renamed into
// place. Entry names are never used as paths, so an archive entry named
// ../../bin/sh has nowhere to go.
//
// Note the digest covers the archive, not the installed binary, so an
// existing local copy cannot be re-verified against it later; the
// functional isRipgrep check is what stands in for that.
func downloadFrom(url string, asset pinnedAsset, dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), downloadBudget)
	defer cancel()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	partial, err := downloadPinned(ctx, url, asset, maxArchiveBytes, dir)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	return extractOneBinary(partial, "rg", filepath.Join(dir, "rg"), maxArchiveBytes)
}

func withinDir(dir, name string) bool {
	rel, err := filepath.Rel(dir, name)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
