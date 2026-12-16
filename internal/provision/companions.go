package provision

// The two companion CLIs: ocellus for browsing (the inbuilt browser was
// retired) and anomis for the security and recon set. ocellus is driven over
// bash; anomis is driven as a mcp addon - ceraa spawns `anomis serve` and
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
	"strconv"
	"strings"
	"sync"
	"time"
)

// The companion CLIs are not pinned to a version: their repos keep only the
// newest dist branch, so a pinned URL 404s the day a new release lands (which
// is exactly how ocellus-0.1.4 vanished). The release list is read at
// provisioning time instead, and the asset is still verified against the
// SHA256SUMS of the branch it came from, so a truncated or swapped download
// is caught before it runs. install.sh resolves the same way.
const (
	companionBudget   = 90 * time.Second
	maxCompanionBytes = 16 << 20
)

type companion struct {
	name        string
	repo        string // GitLab project base URL, public, no auth needed
	versionNeed string // prefix a healthy binary prints under `version`
	library     bool   // a shared library healed beside the binary, not a CLI resolved on PATH
	file        string // on-disk name when it differs from the reported name (empty: name)

	// Library only. A release list says nothing about a shared object, so its
	// dist branch, asset, digest and size stay pinned to the ceraa release
	// whose binary was built against it.
	version    string
	asset      string
	wantSHA256 string
	wantSize   int64
}

var companions = []companion{
	{
		name:        "ocellus",
		repo:        "https://gitlab.com/emperormk01/ocellus",
		versionNeed: "ocellus ",
	},
	{
		name:        "anomis",
		repo:        "https://gitlab.com/emperormk01/anomis",
		versionNeed: "anomis v",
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
	once        sync.Once
	resolveOnce sync.Once
	latest      string
	resolveErr  error
	ok          bool
	note        string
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
		tag, err := st.latestTag(c.repo)
		if err != nil {
			st.note = fmt.Sprintf("could not resolve the latest %s release (%v)", c.name, err)
			return
		}
		version := strings.TrimPrefix(tag, "v")
		asset := c.name + "-" + version + "-linux-amd64"
		base := c.repo + "/-/raw/dist-" + tag
		digest, err := remoteDigest(base+"/SHA256SUMS", asset)
		if err != nil {
			st.note = fmt.Sprintf("could not provision %s (%v)", c.name, err)
			return
		}
		if err := downloadCompanion(base+"/"+asset, local, digest, 0, 0o755); err != nil {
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
		st.note = "provisioned " + c.name + " " + version + " into " + dir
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
		err := downloadCompanion(url, path, c.wantSHA256, c.wantSize, 0o644)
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

// downloadLibraryFallback fetches the library from a non-pinned URL. It
// gets the same transport and file discipline as the pinned path (the
// HTTPS-only redirect client, an unpredictable 0600 temporary file, a
// size cap that errors instead of truncating, a sync, and an atomic
// rename at an explicit 0644), and it refuses anything that is not an
// ELF object of plausible size, so a GitLab error page, an empty
// response or an HTML stub can never end up where dlopen looks.
//
// What it cannot get is a digest check: the fallback branch carries its
// own copy of the library and publishes no digest this build can pin,
// so integrity here rests on TLS to the repo host plus the ELF check
// below. That is a weaker guarantee than the pinned path, stated
// plainly rather than papered over with an invented digest.
func downloadLibraryFallback(url, target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), companionBudget)
	defer cancel()
	partial, written, _, err := downloadToTemp(ctx, url, filepath.Base(target), filepath.Dir(target), maxCompanionBytes)
	if err != nil {
		return fmt.Errorf("fallback fetch: %w", err)
	}
	refuse := func(err error) error {
		_ = os.Remove(partial)
		return err
	}
	if written < 1024 {
		return refuse(fmt.Errorf("fallback asset is only %d bytes", written))
	}
	file, err := os.Open(partial)
	if err != nil {
		return refuse(err)
	}
	var magic [4]byte
	_, readErr := io.ReadFull(file, magic[:])
	_ = file.Close()
	if readErr != nil {
		return refuse(readErr)
	}
	if string(magic[:]) != "\x7fELF" {
		return refuse(fmt.Errorf("fallback asset is not an ELF object (starts %q)", magic[:]))
	}
	return installVerifiedMode(partial, target, 0o644)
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
	return fileMatchesPinned(path, pinnedAsset{name: c.onDiskName(), size: c.wantSize, sha256: c.wantSHA256})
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

// downloadCompanion fetches one asset and enforces the digest (and the
// size, when one is known) before anything is executed or loaded. It
// goes through the same downloadToTemp discipline as the pinned
// cloudflared and ripgrep fetches: the HTTPS-only redirect client, an
// unpredictable 0600 temporary file, streaming through the hash, a cap
// that errors instead of truncating, a sync, and an atomic rename at
// the intended mode, set explicitly only after verification. A failed
// check leaves nothing behind, neither the target nor a partial.
func downloadCompanion(url, target, wantDigest string, wantSize int64, mode os.FileMode) error {
	if wantDigest == "" {
		return fmt.Errorf("no digest to verify %s against", filepath.Base(target))
	}
	if wantSize > maxCompanionBytes {
		return fmt.Errorf("%s is pinned at %d bytes, over the %d byte cap", filepath.Base(target), wantSize, maxCompanionBytes)
	}
	// A known size is also the cap, so an oversized body is refused as
	// oversized; an unknown size is bounded by the companion cap and
	// held to the digest alone.
	capBytes := int64(maxCompanionBytes)
	if wantSize > 0 {
		capBytes = wantSize
	}
	ctx, cancel := context.WithTimeout(context.Background(), companionBudget)
	defer cancel()
	partial, written, digest, err := downloadToTemp(ctx, url, filepath.Base(target), filepath.Dir(target), capBytes)
	if err != nil {
		return err
	}
	if wantSize > 0 && written != wantSize {
		_ = os.Remove(partial)
		return fmt.Errorf("asset is %d bytes, want %d", written, wantSize)
	}
	if digest != wantDigest {
		_ = os.Remove(partial)
		return fmt.Errorf("digest mismatch: got %s, want %s", digest, wantDigest)
	}
	return installVerifiedMode(partial, target, mode)
}

// latestTag resolves a repo's newest release once per process: the daemon may
// ask for the same companion from several paths, and a failed lookup must not
// hit the network again on every call.
func (st *companionState) latestTag(repo string) (string, error) {
	st.resolveOnce.Do(func() {
		st.latest, st.resolveErr = latestRelease(repo)
	})
	return st.latest, st.resolveErr
}

// latestRelease reads a companion repo's release list and returns the newest
// tag, the same choice install.sh makes. Only the newest dist branch survives
// on those repos, so the newest tag is the only URL that reliably exists.
func latestRelease(repo string) (string, error) {
	path := strings.TrimPrefix(repo, "https://gitlab.com/")
	api := "https://gitlab.com/api/v4/projects/" + strings.ReplaceAll(path, "/", "%2F") + "/releases?per_page=100"
	body, err := fetchBounded(api, "release list", maxCompanionBytes)
	if err != nil {
		return "", err
	}
	var releases []struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", err
	}
	tags := make([]string, 0, len(releases))
	for _, r := range releases {
		tags = append(tags, r.TagName)
	}
	if tag := newestTag(tags); tag != "" {
		return tag, nil
	}
	return "", fmt.Errorf("no release published")
}

// newestTag picks the highest major.minor.patch tag and ignores anything it
// cannot read as one (a prerelease suffix, a date tag).
func newestTag(tags []string) string {
	best, bestKey := "", -1
	for _, tag := range tags {
		a := strings.SplitN(strings.TrimPrefix(tag, "v"), ".", 4)
		if len(a) < 3 {
			continue
		}
		major, e1 := strconv.Atoi(a[0])
		minor, e2 := strconv.Atoi(a[1])
		patch, e3 := strconv.Atoi(a[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		if k := major*1000000 + minor*1000 + patch; k > bestKey {
			best, bestKey = tag, k
		}
	}
	return best
}

// remoteDigest reads a branch's SHA256SUMS and returns the digest listed for
// asset, so a download is checked against the branch it actually came from.
func remoteDigest(sumsURL, asset string) (string, error) {
	body, err := fetchBounded(sumsURL, "checksum list", 1<<20)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		// sha256sum writes the path it was given, and the companion repos
		// sign their assets as "./name": strip the prefix before comparing.
		if len(fields) >= 2 && strings.TrimPrefix(fields[len(fields)-1], "./") == asset {
			digest := strings.ToLower(fields[0])
			if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != sha256.Size {
				return "", fmt.Errorf("digest for %s in its SHA256SUMS is not a sha256 digest", asset)
			}
			return digest, nil
		}
	}
	return "", fmt.Errorf("no digest for %s in its SHA256SUMS", asset)
}

// fetchBounded reads a small companion document (the release list, a
// SHA256SUMS) through the same HTTPS-only redirect client as the asset
// downloads: the digest that verifies a binary is only as trustworthy
// as the fetch that carried it, and a redirect down to plain http
// would hand that fetch to whoever sits on the path. The cap errors
// instead of truncating, so an oversized body is refused whole rather
// than parsed as a plausible prefix. The client's transport is the
// cloned default, so proxy environment behaviour is unchanged.
func fetchBounded(url, what string, maxBytes int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), companionBudget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpsRedirectClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s got HTTP %d", what, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds the %d byte cap", what, maxBytes)
	}
	return body, nil
}
