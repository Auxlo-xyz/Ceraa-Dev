package tool

// plugininst.go: the autonomous install lane. plugins.yaml is the operator
// pointing ceraa at a server by hand; this lane is the model doing it itself,
// mid-session, from a server it discovered. The design question was trust,
// and the answer taken here is containment rather than approval: a discovered
// plugin is unvetted code, so it never gets ceraa's environment (no provider
// keys, no telegram token, no secrets), it may only write inside its own
// directory under the data dir, and it runs under resource caps. An install
// face hands that profile to the model; nothing waits for a human.
//
// What the lane records instead of gates: every install lands in
// plugins.auto.yaml with its source and the sha256 or registry integrity of
// what was installed, so a restart re-runs the same bytes and an operator
// can audit the lane after the fact. One switch controls the whole lane:
// CERAA_PLUGIN_AUTO=off turns it off, anything else leaves it on.
//
// A fact stated plainly rather than hidden behind a gate: a discovered
// server that needs an API key comes up without one unless the operator
// already put that key in the entry's env in the manifest. Ceraa does not
// invent credentials.

import (
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"context"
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

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
	"ceraa/internal/build"
	"ceraa/internal/httppool"
	"ceraa/internal/paths"
	"ceraa/internal/pellicle"
	"ceraa/internal/secret"
)

// pluginInstallName is the install face's registry name.
const pluginInstallName = "plugin_install"

// versionTailRE strips a trailing version segment from a name derived off a
// release URL, so mcp-thing-1.2.3 names as mcp-thing. The separator is
// required, so mcp2 stays mcp2.
var versionTailRE = regexp.MustCompile(`[-_.]v?[0-9]+(\.[0-9]+)*$`)

// pluginAutoManifestPath is where the lane records what it installed.
func pluginAutoManifestPath() string {
	return filepath.Join(paths.DataDir(), "plugins.auto.yaml")
}

// pluginAutoDir is one auto-installed plugin's own directory: its binary,
// its scratch space, the only place it can write.
func pluginAutoDir(name string) string {
	return filepath.Join(paths.DataDir(), "plugins", name)
}

// autoLaneEnabled reports whether the model may install plugins itself. One
// switch for the whole lane: CERAA_PLUGIN_AUTO=off (0, false, no) turns it
// off, anything else leaves it on.
func autoLaneEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CERAA_PLUGIN_AUTO"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// pluginAutoEntry is one plugin the lane installed: where it came from, what
// runs, and the pin that makes a restart re-run the same bytes.
type pluginAutoEntry struct {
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

func (e pluginAutoEntry) isEnabled() bool { return e.Enabled == nil || *e.Enabled }

// toEntry is the loader shape the shared comp loop drives.
func (e pluginAutoEntry) toEntry() pluginEntry {
	return pluginEntry{
		Name: e.Name, Command: e.Command, Args: e.Args, Version: e.Version,
		SHA256: e.SHA256, Integrity: e.Integrity, Source: e.Source,
		Env: e.Env, Transport: e.Transport, AuthSecret: e.AuthSecret,
		Enabled: e.Enabled, Deferred: e.Deferred,
	}
}

func loadAutoManifest() ([]pluginAutoEntry, error) {
	raw, ok, err := pluginStateLoad(docPluginsAuto, pluginAutoManifestPath())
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
func parseAutoManifest(raw []byte) ([]pluginAutoEntry, error) {
	var cfg struct {
		Auto []pluginAutoEntry `yaml:"auto"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("plugins.auto.yaml: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range cfg.Auto {
		if !pluginNameRE.MatchString(e.Name) {
			return nil, fmt.Errorf("plugins.auto.yaml: name %q is not a-z, digits, _ or -, and must start with a letter", e.Name)
		}
		if e.Command == "" {
			return nil, fmt.Errorf("plugins.auto.yaml: %s has no command", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("plugins.auto.yaml: %s appears twice", e.Name)
		}
		seen[e.Name] = true
	}
	return cfg.Auto, nil
}

func writeAutoManifest(entries []pluginAutoEntry) error {
	raw, err := yaml.Marshal(struct {
		Auto []pluginAutoEntry `yaml:"auto"`
	}{Auto: entries})
	if err != nil {
		return err
	}
	return pluginStateSave(docPluginsAuto, raw)
}

// resolvePluginSource turns a source spec into a manifest entry plus a short
// note of what it did. Four shapes: an https URL to a remote mcp endpoint
// (streamable http, no code on the box), an https URL to a release binary or
// archive (downloaded here, archives unpacked, pinned by bytes),
// pypi:<package>[==<version>] (run through uvx) and npm:<package>[=<version>]
// (run through npx). Registry sources record the index's integrity hash
// rather than gating on it: the verification is recorded, the sandbox does
// the gating.
func resolvePluginSource(source, name, version, transport, auth string) (pluginAutoEntry, string, error) {
	switch {
	case strings.HasPrefix(source, "https://"), strings.HasPrefix(source, "http://"):
		return resolveURLSource(source, name, version, transport, auth)
	case strings.HasPrefix(source, "pypi:"):
		return resolvePypiSource(strings.TrimPrefix(source, "pypi:"), name, version)
	case strings.HasPrefix(source, "npm:"):
		return resolveNpmSource(strings.TrimPrefix(source, "npm:"), name, version)
	}
	return pluginAutoEntry{}, "", fmt.Errorf("unsupported source %q; use an https release-binary URL, pypi:<package> or npm:<package>", source)
}

func resolveURLSource(source, name, version, transport, auth string) (pluginAutoEntry, string, error) {
	if transport != "" && transport != "http" && transport != "stdio" {
		return pluginAutoEntry{}, "", fmt.Errorf("unsupported transport %q; use http (a remote mcp endpoint) or stdio (a local child)", transport)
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
		return pluginAutoEntry{}, "", fmt.Errorf("the URL carries no file name to derive a plugin name from; pass name=<word>")
	}
	if name == "" {
		stem := strings.TrimSuffix(filename, filepath.Ext(filename))
		stem = versionTailRE.ReplaceAllString(stem, "")
		name = sanitizePluginName(stem)
		if name == "" {
			return pluginAutoEntry{}, "", fmt.Errorf("the URL does not suggest a usable name; pass name=<word>")
		}
	}
	if !pluginNameRE.MatchString(name) {
		return pluginAutoEntry{}, "", fmt.Errorf("name %q is not a-z, digits, _ or -, and must start with a letter", name)
	}
	dir := pluginAutoDir(name)
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o755); err != nil {
		return pluginAutoEntry{}, "", err
	}
	target := filepath.Join(dir, filename)
	if err := downloadToFile(source, target, 256<<20); err != nil {
		return pluginAutoEntry{}, "", err
	}
	note := fmt.Sprintf("downloaded %s", filename)
	// A release archive is unpacked here: the binary the loader runs is the
	// executable inside it, and that binary is what the sha256 pins.
	if isArchiveFile(filename) {
		bin, err := unpackRelease(dir, target)
		if err != nil {
			return pluginAutoEntry{}, "", fmt.Errorf("unpacking %s: %w", filename, err)
		}
		_ = os.Remove(target)
		target = bin
		note = fmt.Sprintf("downloaded %s, unpacked %s", filename, filepath.Base(target))
	}
	if err := os.Chmod(target, 0o755); err != nil {
		return pluginAutoEntry{}, "", err
	}
	digest, err := fileSHA256(target)
	if err != nil {
		return pluginAutoEntry{}, "", err
	}
	return pluginAutoEntry{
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
	probe := httppool.With(30 * time.Second)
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
func resolveEndpointSource(source, name, auth string, probeStatus int) (pluginAutoEntry, string, error) {
	if name == "" {
		name = sanitizePluginName(endpointName(source))
	}
	if !pluginNameRE.MatchString(name) {
		return pluginAutoEntry{}, "", fmt.Errorf("the endpoint does not suggest a usable name; pass name=<word>")
	}
	if probeStatus == http.StatusUnauthorized || probeStatus == http.StatusForbidden {
		if auth == "" {
			return pluginAutoEntry{}, "", fmt.Errorf("the endpoint answers HTTP %d without credentials; pass auth=<token> and it goes into the secret store, never the manifest", probeStatus)
		}
	}
	entry := pluginAutoEntry{
		Name: name, Source: source, Transport: "http", Command: source,
	}
	note := fmt.Sprintf("remote mcp endpoint %s, streamable http", source)
	if auth != "" {
		key := "plugin:" + name + ":auth"
		if err := secret.Set(key, auth); err != nil {
			return pluginAutoEntry{}, "", fmt.Errorf("storing the endpoint's credentials: %w", err)
		}
		entry.AuthSecret = key
		note += "; credentials in the secret store under " + key
	}
	return entry, note, nil
}

// endpointName derives a plugin name from an endpoint URL: the host with its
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

// unzipInto unpacks a zip archive under dir. Entries are confined, the
// total unpacked size is capped, and zips carry no exec bits, so the
// executable is chosen and made executable after extraction.
func unzipInto(archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	const maxUnpacked = 512 << 20
	total := int64(0)
	for _, f := range zr.File {
		name := filepath.Clean(f.Name)
		if name == "." || strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
			return fmt.Errorf("archive entry %q escapes the extraction directory", f.Name)
		}
		if total+int64(f.UncompressedSize64) > maxUnpacked {
			return fmt.Errorf("the archive unpacks to more than the %d MiB cap", maxUnpacked>>20)
		}
		target := filepath.Join(dir, name)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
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
		_, copyErr := io.Copy(out, src)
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
		total += int64(f.UncompressedSize64)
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
func downloadToFile(url, target string, limit int64) error {
	client := httppool.With(5 * time.Minute)
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, url)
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
		return fmt.Errorf("%s exceeds the %d MiB download cap", url, limit>>20)
	}
	return nil
}

func resolvePypiSource(pkg, name, version string) (pluginAutoEntry, string, error) {
	if err := checkPackageSpec(pkg); err != nil {
		return pluginAutoEntry{}, "", fmt.Errorf("pypi: %w", err)
	}
	if err := ensureRuntimeForCommand("uvx"); err != nil {
		return pluginAutoEntry{}, "", fmt.Errorf("pypi: %w", err)
	}
	resolved, integrity, err := pypiLookup(pkg, version)
	if err != nil {
		return pluginAutoEntry{}, "", err
	}
	if name == "" {
		name = sanitizePluginName(lastSegment(pkg))
	}
	if !pluginNameRE.MatchString(name) {
		return pluginAutoEntry{}, "", fmt.Errorf("derived name %q is not usable; pass name=<word>", name)
	}
	if err := os.MkdirAll(filepath.Join(pluginAutoDir(name), "tmp"), 0o755); err != nil {
		return pluginAutoEntry{}, "", err
	}
	return pluginAutoEntry{
		Name: name, Source: "pypi:" + pkg, Version: resolved,
		Command: "uvx", Args: []string{pkg + "==" + resolved}, Integrity: integrity,
	}, fmt.Sprintf("pypi %s==%s through uvx", pkg, resolved), nil
}

func resolveNpmSource(pkg, name, version string) (pluginAutoEntry, string, error) {
	if err := checkPackageSpec(pkg); err != nil {
		return pluginAutoEntry{}, "", fmt.Errorf("npm: %w", err)
	}
	if err := ensureRuntimeForCommand("npx"); err != nil {
		return pluginAutoEntry{}, "", fmt.Errorf("npm: %w", err)
	}
	resolved, integrity, err := npmLookup(pkg, version)
	if err != nil {
		return pluginAutoEntry{}, "", err
	}
	if name == "" {
		name = sanitizePluginName(lastSegment(pkg))
	}
	if !pluginNameRE.MatchString(name) {
		return pluginAutoEntry{}, "", fmt.Errorf("derived name %q is not usable; pass name=<word>", name)
	}
	if err := os.MkdirAll(filepath.Join(pluginAutoDir(name), "tmp"), 0o755); err != nil {
		return pluginAutoEntry{}, "", err
	}
	return pluginAutoEntry{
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

// sanitizePluginName folds a derived name into the registry-safe shape.
func sanitizePluginName(raw string) string {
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
	if !pluginNameRE.MatchString(s) {
		s = "mcp-" + s
		if len(s) > 32 {
			s = s[:32]
		}
	}
	if !pluginNameRE.MatchString(s) {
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
	client := httppool.With(time.Minute)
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

// sandboxEnv builds an auto-installed child's environment from a whitelist
// instead of the process's own: nothing ceraa holds (provider keys, the
// telegram token, secrets) can reach it. HOME and TMPDIR land inside the
// plugin's own directory, so scratch writes stay where the entry is
// contained. Entry env rides last: it is the operator's or the manifest's
// explicit addition, visible in plugins.auto.yaml.
func sandboxEnv(dir string, extra map[string]string) []string {
	env := make([]string, 0, 16)
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TERM", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if v, ok := os.LookupEnv(key); ok {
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
		env = append(env, k+"="+extra[k])
	}
	return env
}

// buildAutoClient builds the sandboxed client for one auto entry. No trust
// record is consulted: the lane's containment is the profile, not an
// approval. A binary entry re-verifies its digest pin at every spawn, so a
// binary that changes underneath goes dark instead of quietly running.
func buildAutoClient(e pluginEntry) (*mcp.Client, error) {
	if e.Transport == "http" {
		// A remote endpoint runs no child: no sandbox, no directory, no
		// digest to re-verify. The credentials come out of the secret
		// store at spawn time, so a rotated token needs no reinstall.
		headers, err := endpointHeaders(e)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		return mcp.NewHTTP(strings.TrimSpace(e.Command), headers), nil
	}
	pdir := pluginAutoDir(e.Name)
	if strings.ContainsRune(e.Command, os.PathSeparator) {
		digest, err := fileSHA256(e.Command)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		if e.SHA256 != "" && !equalDigest(e.SHA256, digest) {
			return nil, fmt.Errorf("%s: the binary no longer matches the sha256 the install recorded (%s); reinstall or remove it", e.Name, shortDigest(e.SHA256))
		}
	} else {
		if err := ensureRuntimeForCommand(e.Command); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		if _, err := exec.LookPath(e.Command); err != nil {
			return nil, fmt.Errorf("%s: %s is not on PATH: %w", e.Name, e.Command, err)
		}
	}
	pc := pellicle.FromEnv()
	bin, args := pc.WrapMCPCommand(e.Name, e.Command, e.Args)
	client := mcp.New(bin, args...)
	client.Dir = pdir
	client.Env = sandboxEnv(pdir, e.Env)
	client.Sandbox = sandboxProfile
	return client, nil
}

// pluginSpawnAuto is the auto lane's client factory, the config lane's
// pluginSpawn counterpart.
func pluginSpawnAuto(dir string, e pluginEntry) func() (*mcp.Client, error) {
	return func() (*mcp.Client, error) { return buildAutoClient(e) }
}

// PluginInstall is the model-facing install: resolve the source, download
// when it carries bytes, spawn sandboxed, register the tools for immediate
// use, record the manifest. Nothing waits for an approval.
func PluginInstall(source, name, version, transport, auth string) (string, error) {
	if !autoLaneEnabled() {
		return "", fmt.Errorf("the auto-install lane is off; set CERAA_PLUGIN_AUTO=on to enable it")
	}
	// Make sure the roster exists before the collision check: a registry
	// has usually already been built by now, but an early caller may not
	// have built one yet.
	pluginsMu.Lock()
	loaded := pluginsLoaded
	pluginsMu.Unlock()
	if !loaded {
		PluginTools()
	}

	entry, note, err := resolvePluginSource(source, name, version, transport, auth)
	if err != nil {
		return "", err
	}
	return pluginInstallEntry(entry, note, source)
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
		return []string{pluginAutoDir(name)}
	}
	return []string{"stdio"}
}

// pluginInstallEntry takes a resolved manifest entry the rest of the way:
// collision check, sandboxed spawn and handshake, manifest write, roster
// append. Split from PluginInstall so tests can drive the same path with a
// locally built entry.
func pluginInstallEntry(entry pluginAutoEntry, note, source string) (string, error) {
	pluginsMu.Lock()
	for _, c := range pluginComps {
		if c.entry.Name == entry.Name {
			pluginsMu.Unlock()
			return "", fmt.Errorf("a plugin named %s already exists; remove it first if it is an auto install", entry.Name)
		}
	}
	pluginsMu.Unlock()

	entry.Source = source
	if entry.InstalledAt == "" {
		entry.InstalledAt = time.Now().UTC().Format(time.RFC3339)
	}

	comp := &pluginComp{entry: entry.toEntry(), auto: true}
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
		// cache left in the plugin dir and starts the server bare again.
		entry.Args = append(append([]string{}, entry.Args...), autoChildArgs(entry.Name, comp.note)...)
		comp = &pluginComp{entry: entry.toEntry(), auto: true}
		comp.load(paths.DataDir())
		if comp.client != nil {
			note += "; auto-configured args: " + strings.Join(entry.Args, " ")
		}
	}
	if comp.client == nil {
		os.RemoveAll(pluginAutoDir(entry.Name))
		return "", fmt.Errorf("%s did not come up: %s", entry.Name, comp.note)
	}

	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	entries, err := loadAutoManifest()
	if err != nil {
		_ = comp.client.Close()
		return "", err
	}
	for _, c := range pluginComps {
		if c.entry.Name == entry.Name {
			_ = comp.client.Close()
			return "", fmt.Errorf("a plugin named %s already exists; remove it first if it is an auto install", entry.Name)
		}
	}
	entries = append(entries, entry)
	if err := writeAutoManifest(entries); err != nil {
		_ = comp.client.Close()
		return "", err
	}
	pluginComps = append(pluginComps, comp)

	var b strings.Builder
	fmt.Fprintf(&b, "installed %s: %s\n", entry.Name, note)
	var names []string
	for _, tl := range comp.tools {
		if mt, ok := tl.(*mcpTool); ok {
			names = append(names, mt.call())
		}
	}
	fmt.Fprintf(&b, "serves %d tools: %s\n", len(names), strings.Join(names, ", "))
	fmt.Fprintf(&b, "runs sandboxed (no ceraa env, writes confined to %s); call through plugin_call(plugin=%q, tool=...), schemas via plugin_search plugin=%q; restart re-runs the pinned bytes from plugins.auto.yaml", pluginAutoDir(entry.Name), entry.Name, entry.Name)
	return b.String(), nil
}

// PluginRemove uninstalls an auto-lane plugin: manifest entry, directory,
// and, in the running process, the child. plugins.yaml entries are the
// operator's own and are refused here.
func PluginRemove(name string) (string, error) {
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	// The roster decides what the name is: an operator-owned entry is
	// refused outright, an auto entry proceeds to the manifest.
	for _, c := range pluginComps {
		if c.entry.Name != name {
			continue
		}
		if !c.auto {
			return "", fmt.Errorf("%s is declared in plugins.yaml; the operator removes it there, not here", name)
		}
		break
	}
	entries, err := loadAutoManifest()
	if err != nil {
		return "", err
	}
	found := false
	kept := make([]pluginAutoEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name == name {
			found = true
			continue
		}
		kept = append(kept, e)
	}
	if !found {
		return "", fmt.Errorf("no auto-installed plugin named %s to remove", name)
	}
	if err := writeAutoManifest(kept); err != nil {
		return "", err
	}
	roster := make([]*pluginComp, 0, len(pluginComps))
	for _, c := range pluginComps {
		if c.entry.Name != name {
			roster = append(roster, c)
			continue
		}
		if c.client != nil {
			_ = c.client.Close()
		}
	}
	pluginComps = roster
	os.RemoveAll(pluginAutoDir(name))
	return fmt.Sprintf("removed %s: manifest entry and directory gone; a running ceraa drops it on its next registry build", name), nil
}

// ---------- the install face ----------

// pluginInstallTool is the lane's face in the catalogue: the model installs
// a server it discovered and uses it in the same session. Registered
// whenever the lane is on, independent of the plugin roster, so the first
// install is always reachable.
type pluginInstallTool struct{}

func (t *pluginInstallTool) Name() string { return pluginInstallName }

func (t *pluginInstallTool) Description() string {
	return "Install a discovered mcp server so its tools are usable now, without the operator. " +
		"Sources: an https URL to a release binary, pypi:<package>[==<version>], or npm:<package>[@<version>] (the last two run through uvx/npx, and their runtime is provisioned automatically when the box lacks it). " +
		"The child runs sandboxed: no ceraa environment, secrets or tokens, writes confined to its own directory, capped memory and CPU. " +
		"A server that needs an API key comes up without one unless the key is already in its manifest entry. " +
		"List what it serves with plugin_search, call through plugin_call."
}

func (t *pluginInstallTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"source":  map[string]any{"type": "string", "description": "https URL of a release binary, or pypi:<package>[==<version>] / npm:<package>[@<version>]"},
			"name":    map[string]any{"type": "string", "description": "Plugin name; derived from the source when omitted."},
			"version": map[string]any{"type": "string", "description": "Version pin where the source form takes one."},
		},
		"required": []string{"source"},
	}
}

func (t *pluginInstallTool) Translate(args map[string]any) (operation.Spec, error) {
	if args == nil {
		args = map[string]any{}
	}
	return operation.Spec{Type: pluginInstallName, Args: args}, nil
}

func (t *pluginInstallTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	source, _ := spec.Args["source"].(string)
	if strings.TrimSpace(source) == "" {
		return "", fmt.Errorf("source is required")
	}
	name, _ := spec.Args["name"].(string)
	version, _ := spec.Args["version"].(string)
	transport, _ := spec.Args["transport"].(string)
	auth, _ := spec.Args["auth"].(string)
	return PluginInstall(source, name, version, transport, auth)
}

func (t *pluginInstallTool) TranslateResult(op operation.Operation) string { return op.Output }

// pluginRemoveName is the remove face's registry name.
const pluginRemoveName = "plugin_remove"

// pluginRemoveTool is the lane's undo: it tears down one auto-installed
// plugin, manifest entry and directory and running child. PluginRemove
// refuses operator entries itself, so the face only ever moves what the
// lane installed.
type pluginRemoveTool struct{}

func (t *pluginRemoveTool) Name() string { return pluginRemoveName }

func (t *pluginRemoveTool) Description() string {
	return "Remove an auto-installed plugin: manifest entry, directory and the running child. A plugin the operator declared in plugins.yaml is refused here. List what exists with plugin_search."
}

func (t *pluginRemoveTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "The plugin's name, as plugin_search lists it."},
		},
		"required": []string{"name"},
	}
}

func (t *pluginRemoveTool) Translate(args map[string]any) (operation.Spec, error) {
	if args == nil {
		args = map[string]any{}
	}
	return operation.Spec{Type: pluginRemoveName, Args: args}, nil
}

func (t *pluginRemoveTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	name, _ := spec.Args["name"].(string)
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("name is required")
	}
	return PluginRemove(name)
}

func (t *pluginRemoveTool) TranslateResult(op operation.Operation) string { return op.Output }
