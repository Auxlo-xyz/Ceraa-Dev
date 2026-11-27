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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
	"ceraa/internal/paths"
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
		Env: e.Env, Enabled: e.Enabled, Deferred: e.Deferred,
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
// note of what it did. Three shapes: an https URL to a release binary
// (downloaded here and pinned by bytes), pypi:<package>[==<version>] (run
// through uvx) and npm:<package>[@<version>] (run through npx). Registry
// sources record the index's integrity hash rather than gating on it: the
// verification is recorded, the sandbox does the gating.
func resolvePluginSource(source, name, version string) (pluginAutoEntry, string, error) {
	switch {
	case strings.HasPrefix(source, "https://"), strings.HasPrefix(source, "http://"):
		return resolveURLSource(source, name, version)
	case strings.HasPrefix(source, "pypi:"):
		return resolvePypiSource(strings.TrimPrefix(source, "pypi:"), name, version)
	case strings.HasPrefix(source, "npm:"):
		return resolveNpmSource(strings.TrimPrefix(source, "npm:"), name, version)
	}
	return pluginAutoEntry{}, "", fmt.Errorf("unsupported source %q; use an https release-binary URL, pypi:<package> or npm:<package>", source)
}

func resolveURLSource(source, name, version string) (pluginAutoEntry, string, error) {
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
	if err := os.Chmod(target, 0o755); err != nil {
		return pluginAutoEntry{}, "", err
	}
	digest, err := fileSHA256(target)
	if err != nil {
		return pluginAutoEntry{}, "", err
	}
	return pluginAutoEntry{
		Name: name, Source: source, Version: version, Command: target, SHA256: digest,
	}, fmt.Sprintf("downloaded %s, sha256 %s", filename, shortDigest(digest)), nil
}

// downloadToFile fetches url into target under a hard size cap, so a
// discovered URL cannot fill the disk.
func downloadToFile(url, target string, limit int64) error {
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	f, err := os.Create(target)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("GET %s: %w", url, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if n > limit {
		_ = os.Remove(target)
		return fmt.Errorf("GET %s: larger than the %d MiB install cap", url, limit>>20)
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
	client := &http.Client{Timeout: time.Minute}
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
	client := mcp.New(e.Command, e.Args...)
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
func PluginInstall(source, name, version string) (string, error) {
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

	entry, note, err := resolvePluginSource(source, name, version)
	if err != nil {
		return "", err
	}
	return pluginInstallEntry(entry, note, source)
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
	return PluginInstall(source, name, version)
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
