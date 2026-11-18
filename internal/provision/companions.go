package provision

// The two companion CLIs Ceraa's prompt drives over bash: ocellus for browsing
// (the inbuilt browser was retired) and anomis for the security and recon set.
// install.sh normally lands both next to ceraa (and the standalone repo
// installers into ~/.local/bin). This provisioning exists for the box that
// only ever got the ceraa binary, or whose install.sh companion legs were
// skipped or failed: the model reaches for `ocellus`, gets "command not
// found", goes hunting, and answers nothing. A missing companion is a silent
// dead end, so the binary heals it itself.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Versions are pinned rather than "latest", for the same reason ripgrep is: a
// tool that decides at runtime what to download is a tool that can be made to
// download something else, and a provisioning step should not have that
// property. The digests are the published SHA256SUMS of each dist branch,
// pinned here so a swapped or truncated asset is caught before it is run.
const (
	ocellusVersion = "0.1.1"
	anomisVersion  = "0.1.0"

	companionBudget   = 90 * time.Second
	maxCompanionBytes = 16 << 20
)

type companion struct {
	name        string
	version     string
	repo        string // GitLab project base URL, public, no auth needed
	asset       string // versioned asset name on the dist branch
	wantSHA256  string
	wantSize    int64
	versionNeed string // substring a healthy binary prints under `version`
}

var companions = []companion{
	{
		name:        "ocellus",
		version:     ocellusVersion,
		repo:        "https://gitlab.com/emperormk01/ocellus",
		asset:       "ocellus-" + ocellusVersion + "-linux-amd64",
		wantSHA256:  "17dda54b523ca38964ceda8988da19fb71f80d80e685b791fcb9d3f222aee07f",
		wantSize:    7344288,
		versionNeed: "ocellus " + ocellusVersion,
	},
	{
		name:        "anomis",
		version:     anomisVersion,
		repo:        "https://gitlab.com/emperormk01/anomis",
		asset:       "anomis-" + anomisVersion + "-linux-amd64",
		wantSHA256:  "58f8816c070b53eeaffb4f4a5eb0e2baaf1717f0a9a93969d1a5dad2f26642a2",
		wantSize:    8990880,
		versionNeed: "anomis v" + anomisVersion,
	},
}

// companionState holds the one download attempt each companion gets per
// process. The Once guards only the download; the cheap resolution checks run
// on every call, so a companion that lands on disk mid-flight is found without
// waiting for a restart.
type companionState struct {
	once sync.Once
	ok   bool
	note string
}

var companionStates = map[string]*companionState{
	"ocellus": {},
	"anomis":  {},
}

// ReportCompanions makes the companions visible at startup, one line each,
// same contract as ripgrep's Report: present-and-where and installed-now are
// different facts, and an operator debugging a box that cannot browse needs to
// tell them apart.
func ReportCompanions(w io.Writer) {
	for _, c := range companions {
		ok, note := ensureCompanion(c)
		if ok && note == "" {
			fmt.Fprintf(w, "ceraa: %s ready\n", c.name)
			continue
		}
		if ok {
			fmt.Fprintf(w, "ceraa: %s ready (%s)\n", c.name, note)
			continue
		}
		fmt.Fprintf(w, "ceraa: %s NOT available: %s\n"+
			"        the prompt names %s over bash, so that surface fails until it lands.\n"+
			"        install.sh normally fetches it; or run that repo's install.sh directly.\n", c.name, note, c.name)
	}
}

// EnsureOcellus reports whether the ocellus CLI is reachable, provisioning it
// if needed. Concurrent callers block on the first download rather than racing
// two of them into the same path.
func EnsureOcellus() bool {
	ok, _ := ensureCompanion(companions[0])
	return ok
}

// EnsureAnomis is EnsureOcellus for the security set.
func EnsureAnomis() bool {
	ok, _ := ensureCompanion(companions[1])
	return ok
}

// ensureCompanion resolves one companion, in the order that is the design:
//
//  1. Whatever is already on PATH wins. Nothing here overrides a working tool.
//  2. The copy install.sh left next to ceraa itself, checked explicitly
//     because that directory is often not on the daemon's PATH either, and
//     this is the one location the running binary can always name.
//  3. The copy the standalone repo installers leave in ~/.local/bin.
//  4. A copy this process provisioned earlier into Ceraa's data directory,
//     which survives a restart without a second download.
//  5. Download the pinned release, verify its digest and size, and install it
//     into Ceraa's data directory.
//
// Wherever the winner lives, its directory is put ahead of PATH in the process
// environment, so the shell tool's `bash -c` resolves the bare name the same
// way this code just did. One resolution, everywhere; there is no second path
// table to drift out of sync.
func ensureCompanion(c companion) (bool, string) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return false, fmt.Sprintf("no published %s build for %s/%s", c.name, runtime.GOOS, runtime.GOARCH)
	}
	if path, err := exec.LookPath(c.name); err == nil && works(path, c) {
		return true, "found on PATH at " + path
	}
	if path, err := nextToSelf(c.name); err == nil && works(path, c) {
		addToPath(filepath.Dir(path))
		return true, "found at " + path
	}
	if path, err := userBin(c.name); err == nil && works(path, c) {
		addToPath(filepath.Dir(path))
		return true, "found at " + path
	}
	dir := binDir()
	local := filepath.Join(dir, c.name)
	if works(local, c) {
		addToPath(dir)
		return true, "using the copy in " + dir
	}
	st := companionStates[c.name]
	st.once.Do(func() {
		url := c.repo + "/-/raw/dist-v" + c.version + "/" + c.asset
		if err := downloadCompanion(url, local, c); err != nil {
			// Not fatal and not noisy: the model sees "command not found"
			// and the startup log carries the reason. Ceraa itself starts.
			st.note = fmt.Sprintf("could not provision %s (%v)", c.name, err)
			return
		}
		if !works(local, c) {
			_ = os.Remove(local)
			st.note = "the downloaded file is not a working " + c.name
			return
		}
		addToPath(dir)
		st.note = "provisioned " + c.name + " " + c.version + " into " + dir
		st.ok = true
	})
	return st.ok, st.note
}

// works is a functional check rather than a file test: a truncated download
// and a wrong binary both pass an existence check, and the failure would then
// be a confusing "command not found" from inside a shell much later.
func works(path string, c companion) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").CombinedOutput()
	return err == nil && strings.Contains(string(out), c.versionNeed)
}

// nextToSelf is where ceraa's own install.sh lands the companions: in the same
// directory as the ceraa binary itself.
func nextToSelf(name string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(self), name), nil
}

// userBin is where the standalone repo installers put their CLIs, checked even
// when the daemon's PATH does not carry it.
func userBin(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("no home directory known")
	}
	return filepath.Join(home, ".local", "bin", name), nil
}

// downloadCompanion fetches the pinned asset, enforces the digest and size
// before anything is executed, and lands it with an atomic rename so a
// half-written file can never be the one on the path.
func downloadCompanion(url, target string, c companion) error {
	ctx, cancel := context.WithTimeout(context.Background(), companionBudget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("release fetch got HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCompanionBytes))
	if err != nil {
		return err
	}
	if int64(len(body)) != c.wantSize {
		return fmt.Errorf("asset is %d bytes, want %d", len(body), c.wantSize)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != c.wantSHA256 {
		return fmt.Errorf("digest mismatch: got %s, want %s", got, c.wantSHA256)
	}
	tmp := target + ".download"
	if err := os.WriteFile(tmp, body, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
