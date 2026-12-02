package provision

// The two companion CLIs: ocellus for browsing (the inbuilt browser was
// retired) and anomis for the security and recon set. ocellus is driven over
// bash; anomis is driven as a plugin addon - ceraa spawns `anomis serve` and
// calls the tool set over mcp with typed arguments (harness/tool), with the
// bash route kept as the fallback.
// install.sh normally lands both next to ceraa (and the standalone repo
// installers into ~/.local/bin). This provisioning exists for the box that
// only ever got the ceraa binary, or whose install.sh companion legs were
// skipped or failed: the model reaches for `ocellus`, gets "command not
// found", goes hunting, and answers nothing. A missing companion is a silent
// dead end, so the binary heals it itself.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	ocellusVersion = "0.1.4"
	anomisVersion  = "0.1.2"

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
	library     bool   // a shared library healed beside the binary, not a CLI resolved on PATH
	file        string // on-disk name when it differs from the reported name (empty: name)
}

var companions = []companion{
	{
		name:        "ocellus",
		version:     ocellusVersion,
		repo:        "https://gitlab.com/emperormk01/ocellus",
		asset:       "ocellus-" + ocellusVersion + "-linux-amd64",
<<<<<<< HEAD
		wantSHA256:  "bcf99361c6d1a91302fe45b9bba080cd6dc1dda0feaadc12931482034aadfab6",
		wantSize:    11219572,
=======
		wantSHA256:  "4cec25a2c5d2ec3065aa3a6b77db92fce94d3193df8143862aee90f3f2ac6b74",
		wantSize:    1034152,
>>>>>>> 39dfc690 (provision: ocellus 0.2.0 pin follows the rebuilt dist (preflight, timeouts, ~id, console/net))
		versionNeed: "ocellus " + ocellusVersion,
	},
	{
		name:        "anomis",
		version:     anomisVersion,
		repo:        "https://gitlab.com/emperormk01/anomis",
		asset:       "anomis-" + anomisVersion + "-linux-amd64",
		wantSHA256:  "06ff4079524b6ca42300f10d100133c024b01e8a5fea049765c1840c69c8437a",
		wantSize:    9384096,
		versionNeed: "anomis v" + anomisVersion,
	},
	// The faze store lives in a Rust cdylib the binary dlopens at startup
	// (internal/fazeffi). It is a library, not a CLI: none of the PATH
	// resolution applies, and it only has to sit next to ceraa, which is the
	// first place the loader looks. Pinned to the ceraa dist branch whose
	// binary it was built to match; the version and digest move together with
	// the next build that ships a changed library.
	{
		name:       "faze-cdylib",
		file:       "libfaze_cdylib.so",
		library:    true,
		version:    "1.3.2",
		repo:       "https://gitlab.com/auxloxyz/ceraa",
		asset:      "dist/libfaze_cdylib.so",
		wantSHA256: "358c3ebf0951627160025ac29e971565a56b6b8847bf1009fe20fd4e06c5dded",
		wantSize:   1293304,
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
	"ocellus":     {},
	"anomis":      {},
	"faze-cdylib": {},
}

// ReportCompanions makes the companions visible at startup, one line each,
// same contract as ripgrep's Report: present-and-where and installed-now are
// different facts, and an operator debugging a box that cannot browse needs to
// tell them apart.
func ReportCompanions(w io.Writer) {
	for _, c := range companions {
		ok, note := ensureCompanion(c)
		if c.name == "anomis" && ok {
			served, tools, serveNote := ServeReady()
			if served {
				note = strings.TrimSpace(note + "; serve face up, " + fmt.Sprint(tools) + " tools")
			} else {
				note = strings.TrimSpace(note + "; serve face NOT answering: " + serveNote)
			}
			fmt.Fprintf(w, "ceraa: %s ready (%s)\n", c.name, note)
			continue
		}
		if ok && note == "" {
			fmt.Fprintf(w, "ceraa: %s ready\n", c.name)
			continue
		}
		if ok {
			fmt.Fprintf(w, "ceraa: %s ready (%s)\n", c.name, note)
			continue
		}
		if c.library {
			fmt.Fprintf(w, "ceraa: %s NOT available: %s\n"+
				"        faze storage fails until %s lands next to the binary.\n"+
				"        install.sh normally fetches it; after it lands, restart ceraa.\n", c.name, note, c.onDiskName())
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

// ServeReady checks that the anomis companion's machine face answers: it
// spawns `anomis serve`, exchanges the one initialize the protocol requires,
// asks for the tool list, and tears the child down. The tool registry does its
// own handshake with a retry (harness/tool), so this is the startup report's
// view, not the runtime path.
func ServeReady() (bool, int, string) {
	if !EnsureAnomis() {
		return false, 0, "anomis is not installed"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "anomis", "serve")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, 0, err.Error()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, 0, err.Error()
	}
	if err := cmd.Start(); err != nil {
		return false, 0, err.Error()
	}
	defer func() { _ = cmd.Process.Kill() }()
	go func() { _ = cmd.Wait() }() // reap the probe child

	// initialize, notifications/initialized, then the tool list; the child is
	// killed by the context when this function returns either way.
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ceraa","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	} {
		if _, err := io.WriteString(stdin, line+"\n"); err != nil {
			return false, 0, "could not reach the serve face: " + err.Error()
		}
	}
	_ = stdin.Close()

	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		var msg struct {
			ID     *int `json:"id"`
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			continue // notifications and other non-responses
		}
		if msg.ID != nil && *msg.ID == 2 {
			if len(msg.Result.Tools) == 0 {
				return false, 0, "serve answered with an empty tool list"
			}
			return true, len(msg.Result.Tools), ""
		}
	}
	if ctx.Err() != nil {
		return false, 0, "serve face did not answer in time"
	}
	return false, 0, "serve face closed without a tool list"
}

// EnsureFazeLibrary heals the faze cdylib before the first faze open needs
// it. Cheap when present: one digest over a megabyte. Bot startup calls it
// before the session database opens, so a box that only ever got the ceraa
// binary heals itself on this boot instead of failing at startup.
func EnsureFazeLibrary() bool {
	for _, c := range companions {
		if c.library {
			ok, _ := ensureCompanion(c)
			return ok
		}
	}
	return false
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
	if c.library {
		return ensureLibrary(c)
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
		if err := downloadCompanion(url, local, c, 0o755); err != nil {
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

// ensureLibrary heals the faze cdylib. It is a library, not a CLI: none of
// the PATH resolution applies, and the file only has to sit next to the ceraa
// binary, which is the first place fazeffi's dlopen looks. The digest is the
// functional check: a library cannot be asked its version the way a CLI can,
// and a truncated download would pass an existence check.
func ensureLibrary(c companion) (bool, string) {
	path, err := nextToSelf(c.onDiskName())
	if err != nil {
		return false, err.Error()
	}
	if fileDigestMatches(path, c) {
		return true, ""
	}
	st := companionStates[c.name]
	st.once.Do(func() {
		url := c.repo + "/-/raw/dist-v" + c.version + "/" + c.asset
		err := downloadCompanion(url, path, c, 0o644)
		if err != nil {
			// The pinned URL is one file on one branch, and a missing branch
			// is a boot-killing outage, not an inconvenience: the Dec 1 2026
			// aux mirror rebuild dropped the pinned dist branch, every fresh
			// boot fetched a GitLab error page instead of the library, and
			// ceraa could not open its session database. The dist branch the
			// running binary itself came from carries the library this exact
			// binary was linked against, so that URL is the fallback. It
			// cannot carry the pinned digest (it is the branch's own copy),
			// so it is checked the way a file is checked before anything can
			// load it: it must be a real ELF object, not an error page.
			if ref := binaryDistRef(); ref != "" && ref != "dist-v"+c.version {
				fallback := c.repo + "/-/raw/" + ref + "/" + c.asset
				if ferr := downloadLibraryFallback(fallback, path); ferr != nil {
					st.note = fmt.Sprintf("could not provision %s (%v; fallback %v)", c.name, err, ferr)
					return
				}
				st.note = fmt.Sprintf("provisioned %s from the %s fallback (pinned URL unavailable)", c.onDiskName(), ref)
				st.ok = true
				return
			}
			// Not fatal: ReportCompanions carries the reason, and ceraa
			// without the library fails at its own open with the same story.
			st.note = fmt.Sprintf("could not provision %s (%v)", c.name, err)
			return
		}
		if !fileDigestMatches(path, c) {
			_ = os.Remove(path)
			st.note = "the downloaded file is not the pinned " + c.onDiskName()
			return
		}
		st.note = "provisioned " + c.onDiskName() + " next to the binary"
		st.ok = true
	})
	return st.ok, st.note
}

// binaryDistRef names the dist branch the running binary came from, when the
// environment carries it (Railway deployments set CERAA_BIN_URL; bare
// installs do not need it, because install.sh lands the library beside the
// binary in the first place). The URL's shape is
// <repo>/-/raw/<ref>/<asset>, and only the ref is wanted here.
func binaryDistRef() string {
	url := os.Getenv("CERAA_BIN_URL")
	i := strings.Index(url, "/-/raw/")
	if i < 0 {
		return ""
	}
	rest := url[i+len("/-/raw/"):]
	if j := strings.Index(rest, "/"); j > 0 {
		return rest[:j]
	}
	return ""
}

// downloadLibraryFallback fetches the library from a non-pinned URL and lands
// it with the same atomic rename as the pinned path. It refuses anything that
// is not an ELF object of plausible size, so a GitLab error page, an empty
// response or an HTML stub can never end up where dlopen looks.
func downloadLibraryFallback(url, target string) error {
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
		return fmt.Errorf("fallback fetch got HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCompanionBytes))
	if err != nil {
		return err
	}
	if len(body) < 1024 {
		return fmt.Errorf("fallback asset is only %d bytes", len(body))
	}
	if string(body[:4]) != "\x7fELF" {
		return fmt.Errorf("fallback asset is not an ELF object (starts %q)", body[:4])
	}
	tmp := target + ".download"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// onDiskName is the file name on disk: the companion's own name unless it
// carries an explicit one.
func (c companion) onDiskName() string {
	if c.file != "" {
		return c.file
	}
	return c.name
}

// fileDigestMatches hashes the file and compares it against the pinned size
// and digest. A library cannot be probed the way a CLI can.
func fileDigestMatches(path string, c companion) bool {
	data, err := os.ReadFile(path)
	if err != nil || int64(len(data)) != c.wantSize {
		return false
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) == c.wantSHA256
}

// selfDir is the directory holding the running ceraa binary. A var so a test
// points the library heal at a scratch directory instead of the test binary's.
var selfDir = func() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Dir(self), nil
}

// nextToSelf is where ceraa's own install.sh lands the companions: in the same
// directory as the ceraa binary itself.
func nextToSelf(name string) (string, error) {
	dir, err := selfDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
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
func downloadCompanion(url, target string, c companion, mode os.FileMode) error {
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
	if err := os.WriteFile(tmp, body, mode); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
