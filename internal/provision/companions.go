package provision

// The companion tools: ocellus for browsing (the inbuilt browser was
// retired), anomis for the security and recon set, and the faze cdylib
// the secret store dlopens. ocellus is driven over bash; anomis is driven
// as a mcp addon, ceraa spawns `anomis serve` and calls the tool set over
// mcp with typed arguments (harness/tool), with the bash route kept as
// the fallback.
// install.sh normally lands all three next to ceraa (and the standalone
// repo installers into ~/.local/bin). This provisioning exists for the
// box that only ever got the ceraa binary, or whose install.sh companion
// legs were skipped or failed: the model reaches for `ocellus`, gets
// "command not found", goes hunting, and answers nothing. A missing
// companion is a silent dead end, so the binary heals it itself.

import (
	"bufio"
	"ceraa/internal/envs"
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
	"syscall"
	"time"
)

// Companions auto-resolve their latest release from GitHub. GitHub is
// where the users and the releases already are, and release downloads
// there cost the project nothing; resolving through auxlo.xyz would
// spend Cloudflare quota on every install's startup check, and GitLab
// is kept as a mirror, not the hot path.
//
// Resolution uses no GitHub API call and no token: the
// /releases/latest redirect names the newest tag, and the assets live
// at predictable /releases/download/<tag>/ URLs. That keeps installs
// clear of the unauthenticated API rate limit entirely. Every download
// is still verified against the SHA256SUMS published with that release,
// so a truncated or swapped download is caught before it runs.
//
// Expected release assets, per companion, linux-amd64:
//   - ocellus: ocellus-linux-amd64, plus SHA256SUMS listing it
//   - anomis: anomis-linux-amd64, plus SHA256SUMS listing it
//   - faze: faze-cdylib-<version>-linux-amd64.tar.gz containing
//     libfaze_cdylib.so, plus SHA256SUMS listing the tarball
//
// A release that carries no such asset yet (the state of the world
// while assets are being attached) is a graceful note, never a startup
// failure: an existing working copy is kept, and a missing one is
// reported the same way any other provisioning failure is.
const (
	companionBudget   = 90 * time.Second
	maxCompanionBytes = 16 << 20
	// companionCheckTTL bounds how often a start re-resolves latest.
	// The resolved version and check time are cached on disk, so a
	// daemon that restarts often does not ping GitHub every boot.
	companionCheckTTL = 24 * time.Hour
)

// githubBaseURL is a var so tests point resolution at a local server.
var githubBaseURL = "https://github.com"

type companion struct {
	name        string
	repo        string // GitHub owner/repo, public, no auth needed
	versionNeed string // prefix a healthy binary prints under `version`
	library     bool   // a shared library healed beside the binary, not a CLI resolved on PATH
	file        string // on-disk name when it differs from the reported name (empty: name)

	// Library only: the compatible range auto-resolution may install.
	// The cdylib is dlopened into this process and speaks a C ABI to
	// the secret store, so latest is gated, not blind: below the floor
	// is older than this build was made against, at or above the
	// ceiling is a new major line whose ABI is not promised. The floor
	// is the oldest faze release line carrying the cdylib tarball this
	// resolver knows how to read; the ceiling moves only with a build
	// that was made against that major.
	floorVersion   string
	ceilingVersion string // exclusive

	// Library bootstrap fallback, used only when no library exists at
	// all and latest-resolution failed: a pinned copy with a compiled-in
	// digest, so a fresh install still self-heals offline of the
	// release assets. It is never used to replace an existing library.
	bootstrapURL    string
	bootstrapSHA256 string
	bootstrapSize   int64
}

var companions = []companion{
	{
		name:        "ocellus",
		repo:        "EmperorMK/ocellus",
		versionNeed: "ocellus ",
	},
	{
		name:        "anomis",
		repo:        "EmperorMK/anomis",
		versionNeed: "anomis v",
	},
	// The memory engine sidecar. Absence degrades to the Markdown
	// and JSONL stores, never to no memory, so provisioning failure
	// here is a warning, not a dead surface. The floor is 0.8.0,
	// the first release with temporal as-of recall, context-linker
	// edges, entity aliases and ranking feedback: an older copy found
	// on disk does not satisfy the resolver, so latest resolution
	// replaces it instead of media capture failing per file. The
	// ceiling is the next major line, whose protocol is not
	// promised to this client.
	{
		name:           "memrie",
		repo:           "EmperorMK/memrie",
		versionNeed:    "memrie ",
		floorVersion:   "0.8.0",
		ceilingVersion: "1.0.0",
	},
	// The faze store lives in a Rust cdylib the binary dlopens at startup
	// (internal/fazeffi). It is a library, not a CLI: none of the PATH
	// resolution applies, and it only has to sit next to ceraa, which is
	// the first place the loader looks.
	{
		name:           "faze-cdylib",
		file:           "libfaze_cdylib.so",
		library:        true,
		repo:           "EmperorMK/Faze",
		floorVersion:   "0.3.0",
		ceilingVersion: "1.0.0",
		bootstrapURL:   "https://github.com/Auxlo-xyz/ceraa/raw/dist-v1.4.9/dist/libfaze_cdylib.so",
		// The library shipped with ceraa dist-v1.3.2, the copy this
		// build line was made against.
		bootstrapSHA256: "358c3ebf0951627160025ac29e971565a56b6b8847bf1009fe20fd4e06c5dded",
		bootstrapSize:   1293304,
	},
}

// assetName names the release asset a companion downloads for version.
// The names are the contract with the release process; see the package
// comment above for the full list.
func (c companion) assetName(version string) string {
	if c.library {
		return "faze-cdylib-" + version + "-linux-amd64.tar.gz"
	}
	return c.name + "-linux-amd64"
}

// companionState holds the one download attempt each companion gets per
// process. The Once guards only the download; the cheap resolution checks run
// on every call, so a companion that lands on disk mid-flight is found without
// waiting for a restart.
type companionState struct {
	once sync.Once
	ok   bool
	note string
	// path is the resolved binary the winner came from, so callers
	// spawn that exact file instead of re-resolving the bare name
	// against PATH a second time.
	path string
}

var companionStates = map[string]*companionState{
	"ocellus":     {},
	"anomis":      {},
	"memrie":      {},
	"faze-cdylib": {},
}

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
		if c.name == "memrie" && !ok {
			fmt.Fprintf(w, "ceraa: memrie NOT available: %s\n"+
				"        memory degrades to the Markdown and JSONL stores; turns are unaffected.\n", note)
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

// CompanionStatus is one companion as found on disk, for the health
// surface. Library marks the faze cdylib, whose absence is a storage
// fault rather than a missing tool.
type CompanionStatus struct {
	Name    string
	OK      bool
	Library bool
	Detail  string
}

// CompanionStatuses reports each companion without provisioning anything:
// no downloads, no PATH edits, no directory creation. Health observes;
// ensureCompanion heals, and conflating the two would make a status poll
// spend network and mutate the install it was asked to describe. The
// resolution order mirrors ensureCompanion's, and a CLI still has to pass
// its version probe, because a truncated file is not a working tool.
func CompanionStatuses() []CompanionStatus {
	out := make([]CompanionStatus, 0, len(companions))
	for _, c := range companions {
		status := CompanionStatus{Name: c.name, Library: c.library}
		if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
			status.Detail = fmt.Sprintf("no published %s build for %s/%s", c.name, runtime.GOOS, runtime.GOARCH)
			out = append(out, status)
			continue
		}
		if c.library {
			path, err := nextToSelf(c.onDiskName())
			switch {
			case err != nil:
				status.Detail = err.Error()
			case isELFFile(path) && recordedDigestMatches(c.name, path):
				status.OK = true
				status.Detail = "found at " + path
			default:
				status.Detail = c.onDiskName() + " is missing or does not match its recorded digest"
			}
			out = append(out, status)
			continue
		}
		candidates := companionCandidates(c)
		status.Detail = c.name + " is not installed"
		for _, candidate := range candidates {
			if trustedCompanionFile(candidate.path, candidate.explicit) && works(candidate.path, c) {
				status.OK = true
				status.Detail = "found at " + candidate.path
				break
			}
		}
		out = append(out, status)
	}
	return out
}

type companionCandidate struct {
	path     string
	explicit bool
}

// companionCandidates is the one resolution order every companion
// surface walks: next to the ceraa binary, the data dir's bin, the
// standalone installers' target, then PATH.
func companionCandidates(c companion) []companionCandidate {
	var candidates []companionCandidate
	if path, err := nextToSelf(c.name); err == nil {
		candidates = append(candidates, companionCandidate{path, true})
	}
	local := filepath.Join(dataDir(), "bin", c.name)
	if recordedDigestMatches(c.name, local) {
		candidates = append(candidates, companionCandidate{local, true})
	}
	if path, err := userBin(c.name); err == nil {
		candidates = append(candidates, companionCandidate{path, true})
	}
	if path, err := exec.LookPath(c.name); err == nil {
		candidates = append(candidates, companionCandidate{path, false})
	}
	return candidates
}

// CompanionPresence is the cheap companion check for per-epoch
// callers such as the prompt environment block: stat and ELF shape
// only, no version probe exec, so a snapshot never stalls a turn on
// a hung companion. OK means present, not
// proven working; CompanionStatuses remains the deep check.
func CompanionPresence() []CompanionStatus {
	out := make([]CompanionStatus, 0, len(companions))
	for _, c := range companions {
		status := CompanionStatus{Name: c.name, Library: c.library}
		if c.library {
			if path, err := nextToSelf(c.onDiskName()); err == nil && isELFFile(path) {
				status.OK = true
				status.Detail = "found at " + path
			} else {
				status.Detail = c.onDiskName() + " is missing"
			}
			out = append(out, status)
			continue
		}
		status.Detail = c.name + " is not installed"
		for _, candidate := range companionCandidates(c) {
			if trustedCompanionFile(candidate.path, candidate.explicit) && isELFFile(candidate.path) {
				status.OK = true
				status.Detail = "found at " + candidate.path
				break
			}
		}
		out = append(out, status)
	}
	return out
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

// EnsureMemrie resolves the memory engine sidecar and returns its
// path. CERAA_MEMRIE_BIN names an explicit binary and wins over
// provisioning. ok=false is a degrade, not a failure: the caller
// serves memory from the old stores.
func EnsureMemrie() (string, bool) {
	if bin := strings.TrimSpace(envs.Raw("CERAA_MEMRIE_BIN")); bin != "" {
		if trustedCompanionFile(bin, true) {
			return bin, true
		}
		return bin, false
	}
	for _, c := range companions {
		if c.name == "memrie" {
			ok, _ := ensureCompanion(c)
			return companionStates["memrie"].path, ok
		}
	}
	return "", false
}

// MemriePath is the last resolved memrie path, "" when unresolved.
// Cheap: no provisioning, for per-turn callers.
func MemriePath() string {
	if bin := strings.TrimSpace(envs.Raw("CERAA_MEMRIE_BIN")); bin != "" {
		return bin
	}
	return companionStates["memrie"].path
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
	path := companionStates["anomis"].path
	if path == "" {
		return false, 0, "anomis resolved without a path"
	}
	cmd := exec.CommandContext(ctx, path, "serve")
	cmd.Env = companionProbeEnv()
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
//  1. The copy install.sh left next to ceraa itself: the location this
//     binary can always name, checked explicitly because that directory
//     is often not on the daemon's PATH.
//  2. A copy this process provisioned earlier into Ceraa's data
//     directory, verified against the digest recorded when it was
//     installed. A copy whose bytes no longer match is never executed,
//     not even to probe its version; it is replaced or reported.
//  3. The copy the standalone repo installers leave in ~/.local/bin.
//  4. Whatever is on PATH, last. PATH used to win, which made any
//     writable directory early in it a companion shim: a planted
//     ocellus or anomis there was probed, trusted, and spawned by the
//     daemon. Candidates from every location must also pass
//     trustedCompanionFile (regular file, not world writable,
//     owned by this user or root, in a directory with the same
//     property, never under the temp dir).
//  5. Resolve the latest GitHub release, verify its digest against the
//     release SHA256SUMS, record that digest, and install it into
//     Ceraa's data directory. A working provisioned copy is only
//     replaced by a newer release, and only once the cached check is
//     stale.
//
// The digest in step 5 is self-referential by design: it proves the
// download matches the release, not that the release is genuine. Latest
// auto-resolution was the operator's explicit direction; signing or
// pinning companion releases would contradict it and is a product
// decision left open, named here rather than hidden.
//
// Wherever the winner lives, its directory is put ahead of PATH in the
// process environment, so the shell tool resolves the bare name the same
// way this code just did. One resolution, everywhere; there is no second
// path table to drift out of sync.
func ensureCompanion(c companion) (bool, string) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return false, fmt.Sprintf("no published %s build for %s/%s", c.name, runtime.GOOS, runtime.GOARCH)
	}
	if c.library {
		return ensureLibrary(c)
	}
	st := companionStates[c.name]
	if path, err := nextToSelf(c.name); err == nil && trustedCompanionFile(path, true) && works(path, c) {
		addToPath(filepath.Dir(path))
		st.path = path
		return true, "found at " + path
	}
	dir := binDir()
	local := filepath.Join(dir, c.name)
	localDigestOK := recordedDigestMatches(c.name, local)
	haveLocal := localDigestOK && trustedCompanionFile(local, true) && works(local, c)
	if haveLocal && cacheFresh(c.name) {
		addToPath(dir)
		st.path = local
		return true, "using the copy in " + dir
	}
	if path, err := userBin(c.name); err == nil && trustedCompanionFile(path, true) && works(path, c) {
		addToPath(filepath.Dir(path))
		st.path = path
		return true, "found at " + path
	}
	if path, err := exec.LookPath(c.name); err == nil && trustedCompanionFile(path, false) && works(path, c) {
		st.path = path
		return true, "found on PATH at " + path
	}
	st.once.Do(func() {
		version, err := resolveLatestVersion(c.repo)
		if err != nil {
			st.note = keepOrNote(c, haveLocal, fmt.Sprintf("could not resolve the latest %s release (%v)", c.name, err))
			st.ok = haveLocal
			return
		}
		if !versionInRange(version, c.floorVersion, c.ceilingVersion) {
			st.note = keepOrNote(c, haveLocal, fmt.Sprintf("latest %s %s is outside the compatible range %s to %s", c.name, version, c.floorVersion, c.ceilingVersion))
			st.ok = haveLocal
			return
		}
		installed := cachedVersion(c.name)
		recordCheck(c.name, version)
		if haveLocal && installed != "" && !versionNewer(version, installed) {
			addToPath(dir)
			st.note = "using the copy in " + dir
			st.ok = true
			return
		}
		asset := c.assetName(version)
		base := releaseDownloadBase(c.repo, version)
		digest, err := remoteDigest(base+"/SHA256SUMS", asset)
		if err != nil {
			st.note = keepOrNote(c, haveLocal, fmt.Sprintf("could not provision %s %s (%v)", c.name, version, err))
			st.ok = haveLocal
			return
		}
		if err := downloadCompanion(base+"/"+asset, local, digest, 0, 0o755); err != nil {
			st.note = keepOrNote(c, haveLocal, fmt.Sprintf("could not provision %s %s (%v)", c.name, version, err))
			st.ok = haveLocal
			return
		}
		if !works(local, c) {
			_ = os.Remove(local)
			st.note = keepOrNote(c, haveLocal, "the downloaded file is not a working "+c.name)
			st.ok = haveLocal
			return
		}
		recordInstalled(c.name, version)
		recordInstalledDigest(c.name, digest)
		addToPath(dir)
		st.note = "provisioned " + c.name + " " + version + " into " + dir
		st.ok = true
	})
	if st.ok {
		addToPath(dir)
		st.path = local
	}
	return st.ok, st.note
}

// trustedCompanionFile reports whether a candidate binary may be probed
// and spawned: a regular executable file, owned by this user or root,
// not writable by others (group writability is a user-private-group default on many systems and is not treated as shared), in a directory with the same
// ownership and writability, and not under the temp directory. A
// symlink is judged by its target. This does not stop a same-user
// planted binary in a trusted location (that user already has code
// execution through bash); it stops the PATH-shim and shared-directory
// routes, which need no such access.
func trustedCompanionFile(path string, explicitLocation bool) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	// A PATH candidate under the temp dir is a shim shape; an explicit
	// location (next to ceraa, the data dir, ~/.local/bin) may
	// legitimately live there on a sandbox box.
	if !explicitLocation && strings.HasPrefix(resolved, filepath.Clean(os.TempDir())+string(os.PathSeparator)) {
		return false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return false
	}
	if info.Mode().Perm()&0o002 != 0 || !ownedBySelfOrRoot(info) {
		return false
	}
	dirInfo, err := os.Stat(filepath.Dir(resolved))
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm()&0o002 != 0 || !ownedBySelfOrRoot(dirInfo) {
		return false
	}
	return true
}

func ownedBySelfOrRoot(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return stat.Uid == 0 || int(stat.Uid) == os.Geteuid()
}

// companionProbeEnv is the scrubbed environment a companion probe or
// serve spawn runs with: a candidate binary must never inherit the
// daemon's credentials just to answer `version`.
func companionProbeEnv() []string {
	env := []string{}
	for _, key := range []string{"PATH", "HOME", "LANG", "LC_ALL", "TERM", "TZ"} {
		if v, ok := envs.Lookup(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// recordedDigestMatches verifies a provisioned copy against the digest
// recorded at install time. No recorded digest (a copy from before
// recording existed) passes on the functional probe alone; a recorded
// digest that no longer matches never passes.
func recordedDigestMatches(name, path string) bool {
	recorded := loadCompanionCache()[name].SHA256
	if recorded == "" {
		return true
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == recorded
}

// keepOrNote phrases a provisioning failure around what is already on
// disk: a working copy kept is a different fact from nothing at all,
// and the startup log has to tell them apart.
func keepOrNote(c companion, haveLocal bool, failure string) string {
	if haveLocal {
		return "keeping the installed " + c.name + "; " + failure
	}
	return failure
}

// works is a functional check rather than a file test: a truncated download
// and a wrong binary both pass an existence check, and the failure would then
// be a confusing "command not found" from inside a shell much later.
func works(path string, c companion) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Env = companionProbeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), c.versionNeed) {
		return false
	}
	if c.floorVersion == "" && c.ceilingVersion == "" {
		return true
	}
	version := companionVersionOf(string(out))
	return version != "" && versionInRange(version, c.floorVersion, c.ceilingVersion)
}

// companionVersionOf reads the first plain major.minor.patch
// version out of a companion's version output, or "" when it
// names none. A ranged companion whose output carries no
// parseable version does not pass works: the resolver then
// provisions a release it can name instead of trusting a binary
// it cannot place.
func companionVersionOf(out string) string {
	for _, field := range strings.FieldsFunc(out, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r == '.')
	}) {
		if _, ok := parseVersion(field); ok {
			return field
		}
	}
	return ""
}

// ensureLibrary heals the faze cdylib. It is a library, not a CLI: none of
// the PATH resolution applies, and the file only has to sit next to the ceraa
// binary, which is the first place fazeffi's dlopen looks.
//
// The primary path auto-resolves the latest Faze release from GitHub,
// gated by the compatible range on the companion entry. A replacement
// lands by atomic rename beside the binary, so the running process keeps
// the inode it already mapped and the new library takes effect on the
// next start. An existing library is never downgraded and never replaced
// on a failed check: offline, missing assets and digest mismatches all
// keep what is there and record why. Only a box with no library at all
// falls back to the pinned bootstrap copy.
func ensureLibrary(c companion) (bool, string) {
	path, err := nextToSelf(c.onDiskName())
	if err != nil {
		return false, err.Error()
	}
	// A recorded digest that no longer matches means the library on
	// disk is not the one this resolver installed: it is replaced,
	// never dlopened on trust.
	have := isELFFile(path) && recordedDigestMatches(c.name, path)
	if have && cacheFresh(c.name) {
		return true, ""
	}
	st := companionStates[c.name]
	st.once.Do(func() {
		version, err := resolveLatestVersion(c.repo)
		if err != nil {
			st.ok, st.note = libraryFallback(c, path, have,
				fmt.Sprintf("could not resolve the latest faze release (%v)", err))
			return
		}
		recordCheck(c.name, version)
		if !versionInRange(version, c.floorVersion, c.ceilingVersion) {
			st.ok, st.note = libraryFallback(c, path, have,
				fmt.Sprintf("latest faze %s is outside the compatible range %s to %s", version, c.floorVersion, c.ceilingVersion))
			return
		}
		if have {
			installed := cachedVersion(c.name)
			if installed != "" && !versionNewer(version, installed) {
				st.ok, st.note = true, ""
				return
			}
			if installed == "" && !fileDigestMatches(path, c) {
				// A library this resolver did not install, of unknown
				// version: replacing it could be a downgrade, so it
				// stays until an operator or install.sh moves it.
				st.ok = true
				st.note = "keeping the installed " + c.onDiskName() + " (version unknown, not replaced)"
				return
			}
		}
		if err := installLibraryRelease(c, path, version); err != nil {
			st.ok, st.note = libraryFallback(c, path, have,
				fmt.Sprintf("could not provision faze %s (%v)", version, err))
			return
		}
		recordInstalled(c.name, version)
		if digest, err := fileDigestHex(path); err == nil {
			recordInstalledDigest(c.name, digest)
		}
		st.ok = true
		st.note = "provisioned " + c.onDiskName() + " " + version + " next to the binary"
	})
	return st.ok, st.note
}

// libraryFallback decides what a failed latest-resolution means: an
// existing library is kept and the failure is a note; no library at all
// tries the pinned bootstrap copy before giving up.
func libraryFallback(c companion, path string, have bool, failure string) (bool, string) {
	if have {
		return true, "keeping the installed " + c.onDiskName() + "; " + failure
	}
	if err := downloadCompanion(c.bootstrapURL, path, c.bootstrapSHA256, c.bootstrapSize, 0o644); err != nil {
		return false, fmt.Sprintf("could not provision %s (%v; bootstrap %v)", c.name, failure, err)
	}
	if !isELFFile(path) {
		_ = os.Remove(path)
		return false, "the bootstrap file is not an ELF object"
	}
	return true, "provisioned " + c.onDiskName() + " from the pinned bootstrap copy"
}

// installLibraryRelease downloads one Faze release's cdylib tarball,
// verifies it against the release SHA256SUMS, and extracts only the
// library entry beside the binary. The tar entry name is never used as
// a path; the destination is the one this code chose.
func installLibraryRelease(c companion, path, version string) error {
	asset := c.assetName(version)
	base := releaseDownloadBase(c.repo, version)
	digest, err := remoteDigest(base+"/SHA256SUMS", asset)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), companionBudget)
	defer cancel()
	partial, _, got, err := downloadToTemp(ctx, base+"/"+asset, asset, filepath.Dir(path), maxCompanionBytes)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	if got != digest {
		return fmt.Errorf("digest mismatch: got %s, want %s", got, digest)
	}
	if err := extractOneFileMode(partial, c.onDiskName(), path, maxCompanionBytes, 0o644); err != nil {
		return err
	}
	if !isELFFile(path) {
		_ = os.Remove(path)
		return fmt.Errorf("the extracted %s is not an ELF object", c.onDiskName())
	}
	return nil
}

// isELFFile reports whether path is a plausible shared library: a
// regular file of plausible size starting with the ELF magic. It is
// the check a library gets where a CLI gets a version probe; an error
// page or truncated download must never be treated as installed.
func isELFFile(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1024 {
		return false
	}
	var magic [4]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == "\x7fELF"
}

// onDiskName is the file name on disk: the companion's own name unless it
// carries an explicit one.
func (c companion) onDiskName() string {
	if c.file != "" {
		return c.file
	}
	return c.name
}

// fileDigestMatches hashes the file and compares it against the pinned
// bootstrap size and digest. A library cannot be probed the way a CLI
// can, so identity with the known-good copy is the check.
func fileDigestMatches(path string, c companion) bool {
	return fileMatchesPinned(path, pinnedAsset{name: c.onDiskName(), size: c.bootstrapSize, sha256: c.bootstrapSHA256})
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
// opentunnel and ripgrep fetches: the HTTPS-only redirect client, an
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

// resolveLatestVersion reads a repo's newest release tag from the
// /releases/latest redirect. No API call, no token: the redirect target
// is the answer, and installs stay clear of the unauthenticated API
// rate limit. A repo with no release answers 404, which is a note, not
// an outage.
func resolveLatestVersion(repo string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), companionBudget)
	defer cancel()
	url := githubBaseURL + "/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	client := httpsRedirectClient()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Stop at the first hop and read the Location ourselves; the
		// tag lives there, the release page body is not needed.
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusMovedPermanently {
		return "", fmt.Errorf("latest release lookup got HTTP %d", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	// The tag is read from the redirect, so the redirect itself is
	// bound: GitHub (or the loopback test seam), never an arbitrary
	// host naming a version the installer then fetches. A relative
	// Location resolves against the request URL first.
	if resolved, err := resp.Location(); err == nil {
		location = resolved.String()
	}
	if !assetHostAllowed(location) {
		return "", fmt.Errorf("latest release redirect to %q is off the asset host allowlist", location)
	}
	i := strings.LastIndex(location, "/releases/tag/")
	if i < 0 {
		return "", fmt.Errorf("latest release redirect %q names no tag", location)
	}
	version := strings.TrimPrefix(location[i+len("/releases/tag/"):], "v")
	if _, ok := parseVersion(version); !ok {
		return "", fmt.Errorf("latest release tag %q is not a version", version)
	}
	return version, nil
}

// releaseDownloadBase is where one release's assets live.
func releaseDownloadBase(repo, version string) string {
	return githubBaseURL + "/" + repo + "/releases/download/v" + version
}

// parseVersion reads a plain major.minor.patch version. Anything else
// (a prerelease suffix, a date tag) is not a version this resolver
// installs.
func parseVersion(version string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// compareVersions orders two plain versions: -1, 0 or 1. An unparseable
// side sorts below a parseable one, so a garbled cache never blocks a
// real release.
func compareVersions(a, b string) int {
	pa, oka := parseVersion(a)
	pb, okb := parseVersion(b)
	if oka != okb {
		if oka {
			return 1
		}
		return -1
	}
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func versionNewer(candidate, installed string) bool {
	return compareVersions(candidate, installed) > 0
}

// versionInRange reports whether version is at or above floor and below
// ceiling (exclusive). An empty bound is open.
func versionInRange(version, floor, ceiling string) bool {
	if floor != "" && compareVersions(version, floor) < 0 {
		return false
	}
	if ceiling != "" && compareVersions(version, ceiling) >= 0 {
		return false
	}
	return true
}

// The companion check cache: what version was last resolved or
// installed, and when the last check ran. It lives in the data
// directory with the rest of Ceraa's state, so uninstalling is still
// deleting one directory. A missing or garbled cache is not an error:
// it just means the next start checks again.
type companionCacheEntry struct {
	Version   string    `json:"version,omitempty"` // last version this resolver installed
	CheckedAt time.Time `json:"checked_at"`        // last latest-resolution attempt
	Latest    string    `json:"latest,omitempty"`  // last version resolution named
	SHA256    string    `json:"sha256,omitempty"`  // digest of the installed bytes, re-verified before use
}

func companionCachePath() string {
	return filepath.Join(dataDir(), "companions.json")
}

func loadCompanionCache() map[string]companionCacheEntry {
	cache := map[string]companionCacheEntry{}
	body, err := os.ReadFile(companionCachePath())
	if err != nil {
		return cache
	}
	_ = json.Unmarshal(body, &cache)
	return cache
}

func saveCompanionCache(cache map[string]companionCacheEntry) {
	body, err := json.Marshal(cache)
	if err != nil {
		return
	}
	dir := dataDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	partial, err := os.CreateTemp(dir, ".companions-*")
	if err != nil {
		return
	}
	name := partial.Name()
	if _, err := partial.Write(body); err != nil {
		partial.Close()
		_ = os.Remove(name)
		return
	}
	if err := partial.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	_ = os.Chmod(name, 0o644)
	if err := os.Rename(name, companionCachePath()); err != nil {
		_ = os.Remove(name)
	}
}

func cacheFresh(name string) bool {
	entry, ok := loadCompanionCache()[name]
	return ok && time.Since(entry.CheckedAt) < companionCheckTTL
}

func cachedVersion(name string) string {
	return loadCompanionCache()[name].Version
}

// recordCheck stamps a resolution attempt so the next start inside the
// TTL does not repeat it.
func recordCheck(name, latest string) {
	cache := loadCompanionCache()
	entry := cache[name]
	entry.CheckedAt = time.Now()
	entry.Latest = latest
	cache[name] = entry
	saveCompanionCache(cache)
}

// recordInstalled remembers which version this resolver put on disk, so
// a later check can tell an upgrade from a downgrade.
func recordInstalled(name, version string) {
	cache := loadCompanionCache()
	entry := cache[name]
	entry.Version = version
	entry.CheckedAt = time.Now()
	entry.Latest = version
	cache[name] = entry
	saveCompanionCache(cache)
}

// recordInstalledDigest remembers the digest of the bytes this resolver
// installed, so a later start can tell its own copy from a swapped one.
func recordInstalledDigest(name, digest string) {
	cache := loadCompanionCache()
	entry := cache[name]
	entry.SHA256 = digest
	cache[name] = entry
	saveCompanionCache(cache)
}

func fileDigestHex(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// remoteDigest reads a release's SHA256SUMS and returns the digest listed
// for asset, so a download is checked against the release it actually
// came from.
func remoteDigest(sumsURL, asset string) (string, error) {
	body, err := fetchBounded(sumsURL, "checksum list", 1<<20)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		// sha256sum writes the path it was given, and release assets
		// are sometimes signed as "./name": strip the prefix first.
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

// fetchBounded reads a small companion document (a SHA256SUMS) through
// the same HTTPS-only redirect client as the asset downloads: the digest
// that verifies a binary is only as trustworthy as the fetch that
// carried it, and a redirect down to plain http would hand that fetch
// to whoever sits on the path. The cap errors instead of truncating, so
// an oversized body is refused whole rather than parsed as a plausible
// prefix. The client's transport is the cloned default, so proxy
// environment behaviour is unchanged.
func fetchBounded(url, what string, maxBytes int64) ([]byte, error) {
	if !assetHostAllowed(url) {
		return nil, fmt.Errorf("refusing %s fetch from non-GitHub asset host in %s", what, url)
	}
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
