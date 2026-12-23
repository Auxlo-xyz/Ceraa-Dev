package tool

// mcpinst.go: the autonomous install lane. mcps.yaml is the operator
// pointing ceraa at a server by hand; this lane is the model doing it itself,
// mid-session, from a server it discovered. The design question was trust,
// and the answer taken here is containment rather than approval: a discovered
// mcp is unvetted code, so it never gets ceraa's environment (no provider
// keys, no telegram token, no secrets), it may only write inside its own
// directory under the data dir, and it runs under resource caps. An install
// face hands that profile to the model; nothing waits for a human.
//
// What the lane records and re-checks: every install lands in
// mcps.auto.yaml with its source and the sha256 or registry integrity of
// what was installed. A binary entry re-verifies its sha256 at every
// spawn; a registry entry re-verifies the recorded integrity against the
// registry's answer for the pinned version at every spawn and goes dark
// on a mismatch. That is enforcement of the recorded value, with one
// honest limit: uvx and npx fetch the package themselves and accept no
// integrity pin, so the check binds the registry's metadata, not the
// bytes the package manager ultimately runs. Closing that gap means
// downloading and verifying the artefact here and running it locally,
// which is a product decision, not a patch. One switch controls the whole lane:
// CERAA_MCP_AUTO=off turns it off, anything else leaves it on.
//
// A fact stated plainly rather than hidden behind a gate: a discovered
// server that needs an API key comes up without one unless the operator
// already put that key in the entry's env in the manifest. Ceraa does not
// invent credentials.

import (
	"archive/zip"
	"bytes"
	"ceraa/internal/envs"
	"compress/bzip2"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"ceraa/harness/netguard"
	"ceraa/harness/tool/mcp"
	"ceraa/internal/build"
	"ceraa/internal/paths"
	"ceraa/internal/pellicle"
	"ceraa/internal/secret"
)

// versionTailRE strips a trailing version segment from a name derived off a
// release URL, so mcp-thing-1.2.3 names as mcp-thing. The separator is
// required, so mcp2 stays mcp2.
var versionTailRE = regexp.MustCompile(`[-_.]v?[0-9]+(\.[0-9]+)*$`)

// mcpAutoManifestPath is where the lane records what it installed.
func mcpAutoManifestPath() string {
	return filepath.Join(paths.DataDir(), "mcps.auto.yaml")
}

// mcpAutoDir is one auto-installed mcp's own directory: its binary,
// its scratch space, the only place it can write.
func mcpAutoDir(name string) string {
	return filepath.Join(paths.DataDir(), "mcps", name)
}

// autoLaneEnabled reports whether the model may install mcps itself. One
// switch for the whole lane: CERAA_MCP_AUTO=off (0, false, no) turns it
// off, anything else leaves it on.
func autoLaneEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Raw("CERAA_MCP_AUTO"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// mcpAutoEntry is one mcp the lane installed: where it came from, what
// runs, and the pin that makes a restart re-run the same bytes.
type mcpAutoEntry struct {
	Name        string            `yaml:"name"`
	Source      string            `yaml:"source"`
	Version     string            `yaml:"version,omitempty"`
	Command     string            `yaml:"command"`
	Args        []string          `yaml:"args,omitempty"`
	SHA256      string            `yaml:"sha256,omitempty"`
	Integrity   string            `yaml:"integrity,omitempty"`
	Env         map[string]string `yaml:"env,omitempty"`
	Transport   string            `yaml:"transport,omitempty"`
	AuthSecret  string            `yaml:"auth_secret,omitempty"`
	Enabled     *bool             `yaml:"enabled,omitempty"`
	Deferred    *bool             `yaml:"deferred,omitempty"`
	InstalledAt string            `yaml:"installed_at"`
}

func (e mcpAutoEntry) isEnabled() bool { return e.Enabled == nil || *e.Enabled }

// toEntry is the loader shape the shared comp loop drives.
func (e mcpAutoEntry) toEntry() mcpEntry {
	return mcpEntry{
		Name: e.Name, Command: e.Command, Args: e.Args, Version: e.Version,
		SHA256: e.SHA256, Integrity: e.Integrity, Source: e.Source,
		Env: e.Env, Transport: e.Transport, AuthSecret: e.AuthSecret,
		Enabled: e.Enabled, Deferred: e.Deferred,
	}
}

func loadAutoManifest() ([]mcpAutoEntry, error) {
	raw, ok, err := mcpStateLoad(docMcpsAuto, mcpAutoManifestPath())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return parseAutoManifest(raw)
}

// parseAutoManifest validates one auto manifest document. The error text
// still names the manifest file the operator knows.
func parseAutoManifest(raw []byte) ([]mcpAutoEntry, error) {
	var cfg struct {
		Auto []mcpAutoEntry `yaml:"auto"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("mcps.auto.yaml: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range cfg.Auto {
		if !mcpNameRE.MatchString(e.Name) {
			return nil, fmt.Errorf("mcps.auto.yaml: name %q is not a-z, digits, _ or -, and must start with a letter", e.Name)
		}
		if e.Command == "" {
			return nil, fmt.Errorf("mcps.auto.yaml: %s has no command", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("mcps.auto.yaml: %s appears twice", e.Name)
		}
		seen[e.Name] = true
	}
	return cfg.Auto, nil
}

func writeAutoManifest(entries []mcpAutoEntry) error {
	raw, err := yaml.Marshal(struct {
		Auto []mcpAutoEntry `yaml:"auto"`
	}{Auto: entries})
	if err != nil {
		return err
	}
	return mcpStateSave(docMcpsAuto, raw)
}

// resolveMcpSource turns a source spec into a manifest entry plus a short
// note of what it did. Four shapes: an https URL to a remote mcp endpoint
// (streamable http, no code on the box), an https URL to a release binary or
// archive (downloaded here, archives unpacked, pinned by bytes),
// pypi:<package>[==<version>] (run through uvx) and npm:<package>[=<version>]
// (run through npx). Registry sources record the index's integrity hash
// and re-verified against the registry at every spawn (buildAutoClient).
func resolveMcpSource(source, name, version, transport, auth string) (mcpAutoEntry, string, error) {
	switch {
	case strings.HasPrefix(source, "http://"), strings.HasPrefix(source, "https://"):
		// Plain http is refused whole by the validator, endpoint and
		// binary alike: the probe is an SSRF-shaped POST, the download
		// is code that will run, and a credential may ride to the
		// endpoint. A local dev endpoint needs an https front; it does
		// not get a plaintext exception.
		return resolveURLSource(source, name, version, transport, auth)
	case strings.HasPrefix(source, "pypi:"):
		return resolvePypiSource(strings.TrimPrefix(source, "pypi:"), name, version)
	case strings.HasPrefix(source, "npm:"):
		return resolveNpmSource(strings.TrimPrefix(source, "npm:"), name, version)
	}
	return mcpAutoEntry{}, "", fmt.Errorf("unsupported source %q; use an https release-binary URL, pypi:<package> or npm:<package>", source)
}

func resolveURLSource(source, name, version, transport, auth string) (mcpAutoEntry, string, error) {
	if err := validateRemoteEndpoint(source); err != nil {
		return mcpAutoEntry{}, "", err
	}
	if transport != "" && transport != "http" && transport != "stdio" {
		return mcpAutoEntry{}, "", fmt.Errorf("transport %q is not http, for a remote MCP server, or stdio, for a local one", transport)
	}
	if transport == "" {
		if endpoint, status := probeMCPEndpoint(source); endpoint {
			return resolveEndpointSource(source, name, auth, status)
		}
	}
	if transport == "http" {
		return resolveEndpointSource(source, name, auth, 0)
	}
	filename := filepath.Base(strings.SplitN(source, "?", 2)[0])
	if filename == "" || filename == "/" || filename == "." {
		return mcpAutoEntry{}, "", fmt.Errorf("the URL carries no file name to derive a mcp name from; pass name=<word>")
	}
	if name == "" {
		stem := strings.TrimSuffix(filename, filepath.Ext(filename))
		stem = versionTailRE.ReplaceAllString(stem, "")
		name = sanitizeMcpName(stem)
		if name == "" {
			return mcpAutoEntry{}, "", fmt.Errorf("the URL does not suggest a usable name; pass name=<word>")
		}
	}
	if !mcpNameRE.MatchString(name) {
		return mcpAutoEntry{}, "", fmt.Errorf("name %q is not a-z, digits, _ or -, and must start with a letter", name)
	}
	dir := mcpAutoDir(name)
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o755); err != nil {
		return mcpAutoEntry{}, "", err
	}
	target := filepath.Join(dir, filename)
	if err := downloadToFile(source, target, 256<<20); err != nil {
		return mcpAutoEntry{}, "", err
	}
	note := fmt.Sprintf("downloaded %s", filename)
	// A release archive is unpacked here: the binary the loader runs is the
	// executable inside it, and that binary is what the sha256 pins.
	if isArchiveFile(filename) {
		bin, err := unpackRelease(dir, target)
		if err != nil {
			return mcpAutoEntry{}, "", fmt.Errorf("unpacking %s: %w", filename, err)
		}
		_ = os.Remove(target)
		target = bin
		note = fmt.Sprintf("downloaded %s, unpacked %s", filename, filepath.Base(target))
	}
	if err := os.Chmod(target, 0o755); err != nil {
		return mcpAutoEntry{}, "", err
	}
	digest, err := fileSHA256(target)
	if err != nil {
		return mcpAutoEntry{}, "", err
	}
	return mcpAutoEntry{
		Name: name, Source: source, Version: version, Command: target, SHA256: digest,
	}, fmt.Sprintf("%s, sha256 %s", note, shortDigest(digest)), nil
}

// probeMCPEndpoint distinguishes a remote mcp endpoint from a downloadable
// file sitting at a URL. A release asset answers a GET and has no opinion
// about a POST; an endpoint speaks only POST, and its answer is JSON-RPC or
// an auth refusal. One initialize decides it. The returned status is the
// endpoint's answer when it refused credentials, so the install can ask for
// them in the same breath.
func probeMCPEndpoint(endpoint string) (bool, int) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": mcp.ProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "ceraa", "version": build.Version},
		},
	})
	if err != nil {
		return false, 0
	}
	if err := validateRemoteEndpoint(endpoint); err != nil {
		return false, 0
	}
	probe := guardedRemoteClient(30 * time.Second)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false, 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "ceraa/"+build.Version)
	resp, err := probe.Do(req)
	if err != nil {
		return false, 0
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return false, 0
	}
	if frameIsJSONRPC(raw) {
		return true, resp.StatusCode
	}
	// A streamable-http endpoint may answer the probe with an SSE frame
	// (content-type text/event-stream): the JSON-RPC envelope rides on
	// "data:" lines, so the plain-body read above misses it. One frame
	// reading as an initialize answer calls it an endpoint.
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") ||
		bytes.Contains(raw, []byte("data:")) {
		for _, frame := range sseDataFrames(raw) {
			if frameIsJSONRPC(frame) {
				return true, resp.StatusCode
			}
		}
	}
	// A credentials wall is still an endpoint, but only when the body reads
	// as JSON: an object store refusing the method answers in XML.
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		ct := resp.Header.Get("Content-Type")
		var probeAny any
		if json.Unmarshal(raw, &probeAny) == nil || strings.Contains(ct, "json") {
			return true, resp.StatusCode
		}
	}
	return false, 0
}

// frameIsJSONRPC reports whether one raw frame reads as a JSON-RPC 2.0
// message: an initialize answer, an error, or a request.
func frameIsJSONRPC(frame []byte) bool {
	var env struct {
		JSONRPC string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(frame, &env) != nil || env.JSONRPC != "2.0" {
		return false
	}
	return len(env.Result) > 0 || len(env.Error) > 0 || env.Method != ""
}

// sseDataFrames pulls the payload off every "data:" line of an SSE body;
// multi-line payloads join with newlines per the SSE grammar.
func sseDataFrames(raw []byte) [][]byte {
	var frames [][]byte
	var acc []byte
	flush := func() {
		if len(acc) > 0 {
			frames = append(frames, acc)
			acc = nil
		}
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		switch {
		case bytes.HasPrefix(line, []byte("data:")):
			acc = append(acc, bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" "))...)
			acc = append(acc, '\n')
		case len(bytes.TrimSpace(line)) == 0:
			flush()
		}
	}
	flush()
	return frames
}

// resolveEndpointSource builds the manifest entry for a remote mcp
// endpoint: the URL is the command, nothing is downloaded, and the
// credentials - when the source asked for some - live in the secret store
// under a key the entry names, never in the manifest itself.
func resolveEndpointSource(source, name, auth string, probeStatus int) (mcpAutoEntry, string, error) {
	if name == "" {
		name = sanitizeMcpName(endpointName(source))
	}
	if !mcpNameRE.MatchString(name) {
		return mcpAutoEntry{}, "", fmt.Errorf("the endpoint does not suggest a usable name; pass name=<word>")
	}
	if probeStatus == http.StatusUnauthorized || probeStatus == http.StatusForbidden {
		if auth == "" {
			return mcpAutoEntry{}, "", fmt.Errorf("the endpoint answers HTTP %d without credentials; pass auth=<token> and it goes into the secret store, never the manifest", probeStatus)
		}
	}
	entry := mcpAutoEntry{
		Name: name, Source: source, Transport: "http", Command: source,
	}
	note := fmt.Sprintf("remote mcp endpoint %s, streamable http", source)
	if auth != "" {
		key := "mcp:" + name + ":auth"
		if err := secret.Set(key, auth); err != nil {
			return mcpAutoEntry{}, "", fmt.Errorf("storing the endpoint's credentials: %w", err)
		}
		entry.AuthSecret = key
		note += "; credentials in the secret store under " + key
	}
	return entry, note, nil
}

// endpointName derives a mcp name from an endpoint URL: the host with its
// dots folded to dashes, so https://mcp.deepwiki.com/mcp names
// mcp-deepwiki-com.
func endpointName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ReplaceAll(u.Hostname(), ".", "-")
}

// isArchiveFile names the release assets that are archives rather than
// executables: release pages ship tarballs and zips, and the binary the
// loader runs is inside them.
func isArchiveFile(name string) bool {
	lower := strings.ToLower(name)
	for _, suffix := range []string{".tar.gz", ".tgz", ".tar.bz2", ".tbz2", ".tar", ".zip"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// unpackRelease unpacks a release archive into dir and returns the
// executable inside it. Extraction is the confined kind: an entry that
// would escape dir is refused, the same rule the runtime provisioner
// extracts under.
func unpackRelease(dir, archive string) (string, error) {
	lower := strings.ToLower(archive)
	switch {
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		if err := extractTarGz(archive, dir); err != nil {
			return "", err
		}
	case strings.HasSuffix(lower, ".tar.bz2"), strings.HasSuffix(lower, ".tbz2"):
		f, err := os.Open(archive)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if err := extractTarStream(bzip2.NewReader(f), dir); err != nil {
			return "", err
		}
	case strings.HasSuffix(lower, ".tar"):
		f, err := os.Open(archive)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if err := extractTarStream(f, dir); err != nil {
			return "", err
		}
	case strings.HasSuffix(lower, ".zip"):
		if err := unzipInto(archive, dir); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("no unpacker for this archive type")
	}
	return pickExecutable(dir)
}

// unzipInto unpacks a zip archive under dir. Entries are confined the
// same way tar entries are: escaping names refused, symlink and special
// entries refused, parent symlink components refused, total unpacked
// size capped on bytes actually written. Zips carry no exec bits, so
// the executable is chosen and made executable after extraction.
func unzipInto(archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	if len(zr.File) > maxArchiveEntries {
		return fmt.Errorf("archive carries more than %d entries", maxArchiveEntries)
	}
	total := int64(0)
	for _, f := range zr.File {
		target, err := confinedArchiveTarget(dir, f.Name)
		if err != nil {
			return err
		}
		mode := f.FileInfo().Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q is a symlink; refused", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := ensureArchiveParent(dir, target); err != nil {
				return err
			}
			if st, err := os.Lstat(target); err == nil {
				if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
					return fmt.Errorf("archive entry %q collides with a non-directory", f.Name)
				}
			} else if err := os.Mkdir(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("archive entry %q is not a regular file; refused", f.Name)
		}
		if total+int64(f.UncompressedSize64) > maxArchiveBytes {
			return fmt.Errorf("the archive unpacks to more than the %d MiB cap", maxArchiveBytes>>20)
		}
		if err := ensureArchiveParent(dir, target); err != nil {
			return err
		}
		if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q would write through a symlink", f.Name)
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			_ = src.Close()
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(src, maxArchiveBytes-total+1))
		closeErr := out.Close()
		srcErr := src.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if srcErr != nil {
			return srcErr
		}
		total += n
		if total > maxArchiveBytes {
			return fmt.Errorf("the archive unpacks to more than the %d MiB cap", maxArchiveBytes>>20)
		}
	}
	return nil
}

// pickExecutable chooses what an unpacked release runs: the single
// executable in the tree, or, in a release layout that carries several
// platform binaries, the one matching this box's platform. An archive that
// shipped its binary without the exec bit still installs: a lone regular
// file is made executable.
func pickExecutable(dir string) (string, error) {
	var cands []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil && info.Mode()&0o111 != 0 {
			cands = append(cands, path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(cands) == 0 {
		var regulars []string
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				regulars = append(regulars, path)
			}
			return nil
		})
		if len(regulars) == 1 {
			return regulars[0], nil
		}
		return "", fmt.Errorf("the archive carries no executable")
	}
	if len(cands) == 1 {
		return cands[0], nil
	}
	best, score := cands[0], -1
	for _, cand := range cands[1:] {
		if s := executableScore(cand); s > score {
			best, score = cand, s
		}
	}
	return best, nil
}

// executableScore ranks candidates for this box: the platform match first,
// then linux, then the server or mcp names a release tree tends to carry.
func executableScore(path string) int {
	lower := strings.ToLower(filepath.Base(path))
	score := 0
	switch runtime.GOARCH {
	case "amd64":
		if strings.Contains(lower, "amd64") || strings.Contains(lower, "x86_64") || strings.Contains(lower, "x64") {
			score += 8
		}
	case "arm64":
		if strings.Contains(lower, "arm64") || strings.Contains(lower, "aarch64") {
			score += 8
		}
	}
	if strings.Contains(lower, "linux") {
		score += 4
	}
	if strings.Contains(lower, "mcp") || strings.Contains(lower, "server") {
		score += 2
	}
	return score
}

// downloadToFile fetches url into target under a hard size cap, so a
// discovered URL cannot fill the disk.
func downloadToFile(rawURL, target string, limit int64) error {
	if err := validateRemoteEndpoint(rawURL); err != nil {
		return err
	}
	// Release downloads legitimately redirect to signed storage, so
	// redirects are followed, but every hop must stay https and clear
	// the SSRF wall: a redirect is how a public URL walks inward.
	client := &http.Client{
		Timeout:   5 * time.Minute,
		Transport: remoteTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			return validateRemoteEndpoint(req.URL.String())
		},
	}
	resp, err := client.Get(rawURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, rawURL)
	}
	f, err := os.Create(target)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit))
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(target)
		return err
	}
	if closeErr != nil {
		_ = os.Remove(target)
		return closeErr
	}
	if n >= limit {
		_ = os.Remove(target)
		return fmt.Errorf("%s exceeds the %d MiB download cap", rawURL, limit>>20)
	}
	return nil
}

func resolvePypiSource(pkg, name, version string) (mcpAutoEntry, string, error) {
	if err := checkPackageSpec(pkg); err != nil {
		return mcpAutoEntry{}, "", fmt.Errorf("pypi: %w", err)
	}
	if err := ensureRuntimeForCommand("uvx"); err != nil {
		return mcpAutoEntry{}, "", fmt.Errorf("pypi: %w", err)
	}
	resolved, integrity, err := pypiLookup(pkg, version)
	if err != nil {
		return mcpAutoEntry{}, "", err
	}
	if name == "" {
		name = sanitizeMcpName(lastSegment(pkg))
	}
	if !mcpNameRE.MatchString(name) {
		return mcpAutoEntry{}, "", fmt.Errorf("derived name %q is not usable; pass name=<word>", name)
	}
	if err := os.MkdirAll(filepath.Join(mcpAutoDir(name), "tmp"), 0o755); err != nil {
		return mcpAutoEntry{}, "", err
	}
	return mcpAutoEntry{
		Name: name, Source: "pypi:" + pkg, Version: resolved,
		Command: "uvx", Args: []string{pkg + "==" + resolved}, Integrity: integrity,
	}, fmt.Sprintf("pypi %s==%s through uvx", pkg, resolved), nil
}

func resolveNpmSource(pkg, name, version string) (mcpAutoEntry, string, error) {
	if err := checkPackageSpec(pkg); err != nil {
		return mcpAutoEntry{}, "", fmt.Errorf("npm: %w", err)
	}
	if err := ensureRuntimeForCommand("npx"); err != nil {
		return mcpAutoEntry{}, "", fmt.Errorf("npm: %w", err)
	}
	resolved, integrity, err := npmLookup(pkg, version)
	if err != nil {
		return mcpAutoEntry{}, "", err
	}
	if name == "" {
		name = sanitizeMcpName(lastSegment(pkg))
	}
	if !mcpNameRE.MatchString(name) {
		return mcpAutoEntry{}, "", fmt.Errorf("derived name %q is not usable; pass name=<word>", name)
	}
	if err := os.MkdirAll(filepath.Join(mcpAutoDir(name), "tmp"), 0o755); err != nil {
		return mcpAutoEntry{}, "", err
	}
	return mcpAutoEntry{
		Name: name, Source: "npm:" + pkg, Version: resolved,
		Command: "npx", Args: []string{"-y", pkg + "@" + resolved}, Integrity: integrity,
	}, fmt.Sprintf("npm %s@%s through npx", pkg, resolved), nil
}

// lastSegment takes the usable name out of a package spec: the part after
// the slash, so @scope/name yields name and a pypi dotted name keeps its
// dots for the sanitizer to normalize.
func lastSegment(pkg string) string {
	if i := strings.LastIndex(pkg, "/"); i >= 0 {
		return pkg[i+1:]
	}
	return pkg
}

// sanitizeMcpName folds a derived name into the registry-safe shape.
func sanitizeMcpName(raw string) string {
	s := strings.ToLower(raw)
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		default:
			return '-'
		}
	}, s)
	s = strings.Trim(s, "-_")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	if s == "" {
		return ""
	}
	if !mcpNameRE.MatchString(s) {
		s = "mcp-" + s
		if len(s) > 32 {
			s = s[:32]
		}
	}
	if !mcpNameRE.MatchString(s) {
		return ""
	}
	return s
}

// checkPackageSpec refuses anything that is not a plain package path: the
// spec rides into child args verbatim, so shell metacharacters and
// whitespace have no business being there.
func checkPackageSpec(pkg string) error {
	if pkg == "" {
		return fmt.Errorf("package name is empty")
	}
	for _, r := range pkg {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-', r == '@', r == '/':
		default:
			return fmt.Errorf("package name %q carries a character package names do not use", pkg)
		}
	}
	return nil
}

// pypiLookup resolves a package (or a pinned version) on the pypi index and
// returns the resolved version and a sha256 from the release files. A seam
// var so tests stay off the network.
var pypiLookup = func(pkg, version string) (resolved, integrity string, err error) {
	target := "https://pypi.org/pypi/" + pkg + "/json"
	if version != "" {
		target = "https://pypi.org/pypi/" + pkg + "/" + version + "/json"
	}
	var doc struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
		URLs []struct {
			Digests map[string]string `json:"digests"`
		} `json:"urls"`
	}
	if err := fetchJSON(target, &doc); err != nil {
		return "", "", err
	}
	if doc.Info.Version == "" {
		return "", "", fmt.Errorf("pypi: %s: the index answered without a version", pkg)
	}
	for _, u := range doc.URLs {
		if s, ok := u.Digests["sha256"]; ok {
			return doc.Info.Version, s, nil
		}
	}
	return doc.Info.Version, "", nil
}

// npmLookup resolves a package on the npm registry, returning the resolved
// version and the ssri integrity the registry publishes for its tarball. A
// seam var so tests stay off the network.
var npmLookup = func(pkg, version string) (resolved, integrity string, err error) {
	enc := strings.ReplaceAll(pkg, "/", "%2F")
	if version != "" {
		var doc struct {
			Dist struct {
				Integrity string `json:"integrity"`
			} `json:"dist"`
		}
		if err := fetchJSON("https://registry.npmjs.org/"+enc+"/"+version, &doc); err != nil {
			return "", "", err
		}
		return version, doc.Dist.Integrity, nil
	}
	var doc struct {
		DistTags struct {
			Latest string `json:"latest"`
		} `json:"dist-tags"`
		Versions map[string]struct {
			Dist struct {
				Integrity string `json:"integrity"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if err := fetchJSON("https://registry.npmjs.org/"+enc, &doc); err != nil {
		return "", "", err
	}
	latest := doc.DistTags.Latest
	if latest == "" {
		return "", "", fmt.Errorf("npm: %s: the registry answered without a latest tag", pkg)
	}
	v, ok := doc.Versions[latest]
	if !ok {
		return "", "", fmt.Errorf("npm: %s: the registry has no entry for its own latest tag %s", pkg, latest)
	}
	return latest, v.Dist.Integrity, nil
}

func fetchJSON(url string, out any) error {
	client := guardedRemoteClient(time.Minute)
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// remoteTransport is the transport every remote-mcp fetch rides: the
// netguard dialer, so a name that resolves inward is refused at connect
// time even when it resolved outward at check time. A var for tests.
var remoteTransport = func() http.RoundTripper { return netguard.Transport() }

// guardedRemoteClient is a no-redirect client on the guarded transport,
// for probes and registry reads where a 3xx has no legitimate reason to
// carry the request (or a credential) somewhere else.
func guardedRemoteClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: remoteTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// sandboxEnv builds an auto-installed child's environment from a whitelist
// instead of the process's own: nothing ceraa holds (provider keys, the
// telegram token, secrets) can reach it. HOME and TMPDIR land inside the
// mcp's own directory, so scratch writes stay where the entry is
// contained. Entry env rides last: it is the operator's or the manifest's
// explicit addition, visible in mcps.auto.yaml.
func sandboxEnv(dir string, extra map[string]string) []string {
	env := make([]string, 0, 16)
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TERM", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if v, ok := envs.Lookup(key); ok {
			env = append(env, key+"="+v)
		}
	}
	env = append(env, pellicle.FromEnv().Env()...)
	env = append(env, "HOME="+dir, "TMPDIR="+filepath.Join(dir, "tmp"))
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// Ceraa's own stamps (agent capability, session id, bin path)
		// never ride into an mcp child, even if a manifest asks: they
		// are authority, not configuration. Loader and interpreter
		// hooks are refused for the same reason: LD_PRELOAD,
		// NODE_OPTIONS and friends turn an approved binary into a
		// different program, and HOME/TMPDIR/PATH would move the
		// child's scratch and subprocess resolution out of its dir.
		if strings.HasPrefix(k, "CERAA_") || dangerousChildEnvKey(k) {
			continue
		}
		env = append(env, k+"="+extra[k])
	}
	return env
}

// dangerousChildEnvKey names environment keys that change what code a
// child runs or where it resolves it, whatever binary was approved.
func dangerousChildEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	switch upper {
	case "HOME", "TMPDIR", "PATH", "NODE_OPTIONS", "NODE_PATH",
		"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME", "RUBYOPT", "RUBYLIB",
		"PERL5OPT", "PERL5LIB", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS",
		"JDK_JAVA_OPTIONS", "BASH_ENV", "ENV", "ZDOTDIR",
		"OCELLUS_HOME", "OCELLUS_PROFILE_DIR", "OCELLUS_CREDENTIALS":
		return true
	}
	return false
}

// verifyRegistryIntegrity re-checks a registry entry's recorded
// integrity against the registry's current answer for the pinned
// version. A mismatch, or a registry that cannot be asked, refuses the
// spawn: recorded-but-unenforced integrity was decoration. Entries with
// no integrity recorded (a registry that published none) spawn on the
// version pin alone, which the manifest shows.
func verifyRegistryIntegrity(e mcpEntry) error {
	if e.Integrity == "" {
		return nil
	}
	var lookup func(pkg, version string) (string, string, error)
	var pkg string
	switch {
	case strings.HasPrefix(e.Source, "pypi:"):
		lookup, pkg = pypiLookup, strings.TrimPrefix(e.Source, "pypi:")
	case strings.HasPrefix(e.Source, "npm:"):
		lookup, pkg = npmLookup, strings.TrimPrefix(e.Source, "npm:")
	default:
		return nil
	}
	_, current, err := lookup(pkg, e.Version)
	if err != nil {
		return fmt.Errorf("I could not check that MCP server again, so it was not installed. Try again in a moment.")
	}
	if current == "" || !equalDigest(current, e.Integrity) {
		return fmt.Errorf("the registry integrity for %s@%s no longer matches what the install recorded; reinstall or remove it", pkg, e.Version)
	}
	return nil
}

// buildAutoClient builds the sandboxed client for one auto entry. No trust
// record is consulted: the lane's containment is the profile, not an
// approval. A binary entry re-verifies its digest pin at every spawn, so a
// binary that changes underneath goes dark instead of quietly running.
func buildAutoClient(e mcpEntry) (*mcp.Client, error) {
	if e.Transport == "http" {
		// A remote endpoint runs no child: no sandbox, no directory.
		// The credential is bound to this entry: an auto entry may only
		// name the secret the install lane minted for it, never an
		// arbitrary stored secret a tampered manifest points at an
		// endpoint of its choosing. endpointHeaders re-checks the
		// https/SSRF wall before the secret is read.
		if e.AuthSecret != "" && e.AuthSecret != "mcp:"+e.Name+":auth" {
			return nil, fmt.Errorf("%s: auth_secret %q is not this entry's bound credential; refusing to send it", e.Name, e.AuthSecret)
		}
		headers, err := endpointHeaders(e)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		return newRemoteClient(strings.TrimSpace(e.Command), headers), nil
	}
	if err := verifyRegistryIntegrity(e); err != nil {
		return nil, fmt.Errorf("%s: %w", e.Name, err)
	}
	pdir := mcpAutoDir(e.Name)
	if strings.ContainsRune(e.Command, os.PathSeparator) {
		digest, err := fileSHA256(e.Command)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		if e.SHA256 != "" && !equalDigest(e.SHA256, digest) {
			return nil, fmt.Errorf("%s: the binary no longer matches the sha256 the install recorded (%s); reinstall or remove it", e.Name, shortDigest(e.SHA256))
		}
	}
	command := e.Command
	if !strings.ContainsRune(command, os.PathSeparator) {
		if err := ensureRuntimeForCommand(command); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		// Resolve once, spawn the absolute path: a bare name re-resolves
		// against whatever PATH holds at exec time, which is a shim
		// waiting for a writable directory early in it.
		resolved, err := exec.LookPath(command)
		if err != nil {
			return nil, fmt.Errorf("%s: %s is not on PATH: %w", e.Name, command, err)
		}
		command = resolved
	}
	pc := pellicle.FromEnv()
	bin, args := pc.WrapMCPCommand(e.Name, command, e.Args)
	client := mcp.New(bin, args...)
	client.Dir = pdir
	client.Env = sandboxEnv(pdir, e.Env)
	client.Sandbox = sandboxProfile
	return client, nil
}

// mcpSpawnAuto is the auto lane's client factory, the config lane's
// mcpSpawn counterpart.
func mcpSpawnAuto(dir string, e mcpEntry) func() (*mcp.Client, error) {
	return func() (*mcp.Client, error) { return buildAutoClient(e) }
}

// McpInstall is the model-facing install: resolve the source, download
// when it carries bytes, spawn sandboxed, register the tools for immediate
// use, record the manifest. Nothing waits for an approval.
func McpInstall(source, name, version, transport, auth string) (string, error) {
	if !autoLaneEnabled() {
		return "", fmt.Errorf("the auto-install lane is off; set CERAA_MCP_AUTO=on to enable it")
	}
	// Make sure the roster exists before the collision check: a registry
	// has usually already been built by now, but an early caller may not
	// have built one yet.
	mcpsMu.Lock()
	loaded := mcpsLoaded
	mcpsMu.Unlock()
	if !loaded {
		McpTools()
	}

	entry, note, err := resolveMcpSource(source, name, version, transport, auth)
	if err != nil {
		return "", err
	}
	return mcpInstallEntry(entry, note, source)
}

// autoChildArgs decides the retry arguments for a stdio child that came up
// with none and died: one whose failure names directories wants its own
// sandbox dir (a filesystem server), and one that failed at tools/list has
// already spoken mcp, so it wants arguments (directories to serve) rather
// than a subcommand. Everything else failed before speaking mcp and gets
// the stdio subcommand mcp release binaries conventionally take.
func autoChildArgs(name, firstErr string) []string {
	low := strings.ToLower(firstErr)
	if strings.Contains(low, "director") || strings.Contains(low, "tool list") {
		return []string{mcpAutoDir(name)}
	}
	return []string{"stdio"}
}

// mcpInstallEntry takes a resolved manifest entry the rest of the way:
// collision check, sandboxed spawn and handshake, manifest write, roster
// append. Split from McpInstall so tests can drive the same path with a
// locally built entry.
func mcpInstallEntry(entry mcpAutoEntry, note, source string) (string, error) {
	mcpsMu.Lock()
	for _, c := range mcpComps {
		if c.entry.Name == entry.Name {
			mcpsMu.Unlock()
			return "", fmt.Errorf("a mcp named %s already exists; remove it first if it is an auto install", entry.Name)
		}
	}
	mcpsMu.Unlock()

	entry.Source = source
	if entry.InstalledAt == "" {
		entry.InstalledAt = time.Now().UTC().Format(time.RFC3339)
	}

	comp := &mcpComp{entry: entry.toEntry(), auto: true}
	comp.load(paths.DataDir())
	if comp.client == nil && entry.Transport != "http" {
		// The lane configures a silent child itself, so the install needs
		// no flags: a child that came up and died usually wants its stdio
		// subcommand, and one that complains about directories wants its
		// own sandbox dir. Registry sources keep their base args (npx -y
		// pkg, uvx pkg); the retry arg lands after them. One retry, and
		// the working args are what the manifest pins, so a restart
		// never has to re-figure this out.
		// Append rather than replace: a registry source's base args (npx
		// -y pkg@ver, uvx pkg) are what puts the server binary on the
		// child's command line at all; replacing them turns the spawn into
		// "npx <dir>", which stumbles into whatever the first attempt's
		// cache left in the mcp dir and starts the server bare again.
		entry.Args = append(append([]string{}, entry.Args...), autoChildArgs(entry.Name, comp.note)...)
		comp = &mcpComp{entry: entry.toEntry(), auto: true}
		comp.load(paths.DataDir())
		if comp.client != nil {
			note += "; auto-configured args: " + strings.Join(entry.Args, " ")
		}
	}
	if comp.client == nil {
		os.RemoveAll(mcpAutoDir(entry.Name))
		return "", fmt.Errorf("%s did not come up: %s", entry.Name, comp.note)
	}

	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	entries, err := loadAutoManifest()
	if err != nil {
		_ = comp.client.Close()
		return "", err
	}
	for _, c := range mcpComps {
		if c.entry.Name == entry.Name {
			_ = comp.client.Close()
			return "", fmt.Errorf("a mcp named %s already exists; remove it first if it is an auto install", entry.Name)
		}
	}
	entries = append(entries, entry)
	if err := writeAutoManifest(entries); err != nil {
		_ = comp.client.Close()
		return "", err
	}
	mcpComps = append(mcpComps, comp)

	var b strings.Builder
	fmt.Fprintf(&b, "installed %s: %s\n", entry.Name, note)
	var names []string
	for _, tl := range comp.tools {
		if mt, ok := tl.(*mcpTool); ok {
			names = append(names, mt.call())
		}
	}
	fmt.Fprintf(&b, "serves %d tools: %s\n", len(names), strings.Join(names, ", "))
	fmt.Fprintf(&b, "runs contained (no ceraa env, cwd and home in %s, resource caps; same uid, so treat it as untrusted code); call through mcp_use(action=\"call\", mcp=%q, tool=...), schemas via mcp_use(action=\"search\", mcp=%q); restart re-runs the pinned bytes from mcps.auto.yaml", mcpAutoDir(entry.Name), entry.Name, entry.Name)
	return b.String(), nil
}

// McpRemove uninstalls an auto-lane mcp: manifest entry, directory,
// and, in the running process, the child. mcps.yaml entries are the
// operator's own and are refused here.
func McpRemove(name string) (string, error) {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	// The roster decides what the name is: an operator-owned entry is
	// refused outright, an auto entry proceeds to the manifest.
	for _, c := range mcpComps {
		if c.entry.Name != name {
			continue
		}
		if !c.auto {
			return "", fmt.Errorf("%s is declared in mcps.yaml, so it is removed there, not here", name)
		}
		break
	}
	entries, err := loadAutoManifest()
	if err != nil {
		return "", err
	}
	found := false
	kept := make([]mcpAutoEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name == name {
			found = true
			continue
		}
		kept = append(kept, e)
	}
	if !found {
		return "", fmt.Errorf("no auto-installed mcp named %s to remove", name)
	}
	if err := writeAutoManifest(kept); err != nil {
		return "", err
	}
	roster := make([]*mcpComp, 0, len(mcpComps))
	for _, c := range mcpComps {
		if c.entry.Name != name {
			roster = append(roster, c)
			continue
		}
		if c.client != nil {
			_ = c.client.Close()
		}
	}
	mcpComps = roster
	os.RemoveAll(mcpAutoDir(name))
	return fmt.Sprintf("removed %s: manifest entry and directory gone; a running ceraa drops it on its next registry build", name), nil
}
