package tool

// mcpuse.go: third-party mcps as config-driven mcp companions. The
// anomis companion is pinned and provisioned by ceraa itself; a mcp is a
// server the operator points ceraa at by hand, in mcps.yaml in the data
// dir, and ceraa spawns it, speaks the same protocol, and registers whatever
// tools it serves. The loop is the anomis loop generalized: one child per
// entry, one client each, the same mcpTool adapter.
//
// The difference is trust. A mcp is code on this box running with ceraa's
// privileges, and nothing in the config says the operator has read it. So a
// mcp's first spawn waits for an explicit yes: the operator runs
// `ceraa mcp approve <name>`, which records a digest of the entry's whole
// effective configuration in mcps.trust.yaml, and only a matching record
// lets the spawn through. The digest covers the resolved binary and its
// sha256, the args (including the contents of any script an interpreter
// shim would run), the env, the transport, the auth secret's name, and
// whether operator hosts may be forwarded: approving a binary while its
// args, env or endpoint could be swapped underneath was approving a
// different program than the one that runs. A remote http endpoint is
// approved the same way, over its URL and credential binding. Any change
// lapses the approval and the mcp goes back to pending.
//
// Mcp tools register under `name.tool` so two mcps serving the same
// tool name cannot collide, and the builtin anomis set keeps its bare names
// for recorded sessions.

import (
	"ceraa/internal/envs"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
	"ceraa/internal/paths"
	"ceraa/internal/pellicle"
	"ceraa/internal/secret"
)

// mcpEntry is one third-party mcp as the operator writes it in
// mcps.yaml under the `mcps` key.
type mcpEntry struct {
	Name       string            `yaml:"name"`
	Command    string            `yaml:"command"`
	Args       []string          `yaml:"args"`
	Version    string            `yaml:"version"`
	SHA256     string            `yaml:"sha256"`
	Integrity  string            `yaml:"integrity"`
	Source     string            `yaml:"source"`
	Env        map[string]string `yaml:"env"`
	Transport  string            `yaml:"transport"`
	AuthSecret string            `yaml:"auth_secret"`
	Enabled    *bool             `yaml:"enabled"`
	Deferred   *bool             `yaml:"deferred"`
	// OperatorHosts passes the coordinator's operator_hosts key (the hosts
	// the human named, derived from the transcript) to this child's tools.
	// Default off: it is user-derived content, and a third-party server has
	// no contract to receive it. The anomis companion's gate reads the key,
	// so its entry sets true.
	OperatorHosts *bool `yaml:"operator_hosts"`
}

func (e mcpEntry) isEnabled() bool { return e.Enabled == nil || *e.Enabled }

// isDeferred defaults true: a third-party mcp's schemas stay out of the
// model's tools array, so the catalogue does not grow with every mcp
// installed and the array the model sees stays byte-stable across the
// session, which is what keeps the prompt-cache prefix alive. An operator
// who wants a mcp's tools riding in the catalogue the old way marks the
// entry `deferred: false`.
func (e mcpEntry) isDeferred() bool { return e.Deferred == nil || *e.Deferred }

// isOperatorHosts defaults false; see the field comment on mcpEntry.
func (e mcpEntry) isOperatorHosts() bool { return e.OperatorHosts != nil && *e.OperatorHosts }

// mcpNameRE keeps a mcp's name filesystem- and registry-safe: it
// becomes both a key in the trust file and the prefix of every tool name the
// registry hands the model.
var mcpNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// McpConfigPath is where the operator declares mcps.
func McpConfigPath() string { return filepath.Join(paths.DataDir(), "mcps.yaml") }

// McpTrustPath is where `ceraa mcp approve` records the yes.
func McpTrustPath() string { return filepath.Join(paths.DataDir(), "mcps.trust.yaml") }

func loadMcps() ([]mcpEntry, error) {
	raw, ok, err := mcpStateLoad(docMcpsConfig, McpConfigPath())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return parseMcps(raw)
}

// parseMcps validates one mcp config document. The error text still
// names the operator's mcps.yaml, the file people edit.
func parseMcps(raw []byte) ([]mcpEntry, error) {
	var cfg struct {
		Mcps []mcpEntry `yaml:"mcps"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("mcps.yaml could not be read. Fix that file, then try again.")
	}
	seen := map[string]bool{}
	for _, e := range cfg.Mcps {
		if !mcpNameRE.MatchString(e.Name) {
			return nil, fmt.Errorf("In mcps.yaml, the name %q does not work. Use a-z, digits, _ or -, starting with a letter.", e.Name)
		}
		if e.Command == "" {
			return nil, fmt.Errorf("In mcps.yaml, %s has no command. Add one, then try again.", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("In mcps.yaml, %s appears twice. Keep one entry, then try again.", e.Name)
		}
		seen[e.Name] = true
	}
	return cfg.Mcps, nil
}

// mcpTrustEntry is one approval: the digests the operator saw when they
// said yes, and when. SHA256 is the binary digest alone, kept for display;
// ConfigSHA256 is the full-configuration digest the gate actually checks.
// A record without it predates full-config approval and does not pass.
type mcpTrustEntry struct {
	SHA256       string `yaml:"sha256"`
	ConfigSHA256 string `yaml:"config_sha256,omitempty"`
	ApprovedAt   string `yaml:"approved_at"`
}

func loadTrust() (map[string]mcpTrustEntry, error) {
	raw, ok, err := mcpStateLoad(docMcpsTrust, McpTrustPath())
	if err != nil {
		return nil, err
	}
	if !ok {
		return map[string]mcpTrustEntry{}, nil
	}
	var tf struct {
		Approved map[string]mcpTrustEntry `yaml:"approved"`
	}
	if err := yaml.Unmarshal(raw, &tf); err != nil {
		return nil, fmt.Errorf("mcps.trust.yaml could not be read, so approvals cannot be checked. Fix that file, then try again.")
	}
	if tf.Approved == nil {
		tf.Approved = map[string]mcpTrustEntry{}
	}
	return tf.Approved, nil
}

func writeTrust(approved map[string]mcpTrustEntry) error {
	raw, err := yaml.Marshal(struct {
		Approved map[string]mcpTrustEntry `yaml:"approved"`
	}{Approved: approved})
	if err != nil {
		return err
	}
	return mcpStateSave(docMcpsTrust, raw)
}

// errMcpUntrusted marks the gate refusal. The loader keeps re-checking
// these on every registry build instead of backing off: the answer lives in
// the trust file, and an approval should be picked up on the next build,
// not a minute after one.
var errMcpUntrusted = errors.New("that MCP tool server is not approved yet, so it did not start. Approve it first.")

// mcpGate resolves the entry, digests its full effective configuration,
// and checks the pin and the trust record. It returns the child binary
// path (or the endpoint URL for a remote entry), never a client: the gate
// is the part that must be testable without spawning anything.
func mcpGate(dir string, e mcpEntry) (string, error) {
	if e.Transport == "http" {
		// A remote endpoint is not code on this box, but it is a
		// destination a credential is sent to and a source of tool
		// descriptions and results the model reads. It waits for the
		// same explicit yes as a local child, over the URL and the
		// auth-secret binding, and it must clear the https/SSRF wall
		// before approval is even consulted.
		if err := validateRemoteEndpoint(e.Command); err != nil {
			return "", fmt.Errorf("%s: %w", e.Name, err)
		}
		digest, err := mcpApprovalDigest(e, "", "")
		if err != nil {
			return "", fmt.Errorf("%s: %w", e.Name, err)
		}
		if err := checkTrust(e, digest, ""); err != nil {
			return "", err
		}
		return strings.TrimSpace(e.Command), nil
	}
	if e.Transport != "" && e.Transport != "stdio" {
		return "", fmt.Errorf("%s uses transport %q, which does not work here. Use stdio or http in mcps.yaml.", e.Name, e.Transport)
	}
	path, err := resolveMcpCommand(e.Command)
	if err != nil {
		return "", err
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", e.Name, err)
	}
	if e.SHA256 != "" && !equalDigest(e.SHA256, digest) {
		return "", fmt.Errorf("%s did not start because its file changed since it was pinned in mcps.yaml (sha256 %s). Check it, then approve it again.", e.Name, shortDigest(digest))
	}
	configDigest, err := mcpApprovalDigest(e, path, digest)
	if err != nil {
		return "", fmt.Errorf("%s: %w", e.Name, err)
	}
	if err := checkTrust(e, configDigest, digest); err != nil {
		return "", err
	}
	return path, nil
}

// checkTrust compares one entry's current approval digest with the record
// on file. A legacy record with no config digest never passes: it approved
// a binary, not this configuration.
func checkTrust(e mcpEntry, configDigest, binaryDigest string) error {
	approved, err := loadTrust()
	if err != nil {
		return err
	}
	rec, ok := approved[e.Name]
	shown := configDigest
	if binaryDigest != "" {
		shown = binaryDigest
	}
	if !ok {
		return fmt.Errorf("%w: %s has no approval on file; run `ceraa mcp approve %s` after reading its configuration (digest %s)", errMcpUntrusted, e.Name, e.Name, shortDigest(shown))
	}
	if rec.ConfigSHA256 == "" {
		return fmt.Errorf("%w: %s was approved on %s under the old binary-only scheme; approve it again so the approval covers its full configuration", errMcpUntrusted, e.Name, rec.ApprovedAt)
	}
	if !equalDigest(rec.ConfigSHA256, configDigest) {
		return fmt.Errorf("%w: %s was approved on %s over a configuration that has since changed (command, args, env, endpoint or credential binding); approve it again to keep it running", errMcpUntrusted, e.Name, rec.ApprovedAt)
	}
	return nil
}

// mcpApprovalDigest digests everything that decides what actually runs or
// where a credential goes: the entry as written, the resolved binary and
// its content, the script files an interpreter shim would execute, the
// env (values included, in the digest only), the transport and endpoint,
// the auth secret's name, and the operator-hosts forwarding switch.
// Enabled and deferred are excluded: they change whether and how tools
// are catalogued, not what runs, and toggling them must not force a
// re-approval of an unchanged program.
func mcpApprovalDigest(e mcpEntry, resolvedPath, binaryDigest string) (string, error) {
	type scriptDigest struct {
		Arg    int    `json:"arg"`
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	}
	scripts := []scriptDigest{}
	if resolvedPath != "" && isInterpreterShim(resolvedPath) {
		for i, arg := range e.Args {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			// The child runs in the workspace root or its own dir, so a
			// relative script arg resolves there, not against wherever
			// the daemon happens to sit.
			candidates := []string{arg}
			if !filepath.IsAbs(arg) {
				if root := strings.TrimSpace(envs.Raw("CERAA_WORKSPACE_ROOT")); root != "" {
					candidates = append(candidates, filepath.Join(root, arg))
				}
				candidates = append(candidates, filepath.Join(mcpAutoDir(e.Name), arg))
			}
			scriptPath := ""
			for _, candidate := range candidates {
				if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
					scriptPath = candidate
					break
				}
			}
			if scriptPath == "" {
				continue
			}
			digest, err := fileSHA256(scriptPath)
			if err != nil {
				return "", err
			}
			abs, _ := filepath.Abs(scriptPath)
			scripts = append(scripts, scriptDigest{Arg: i, Path: abs, SHA256: digest})
			if len(scripts) >= 8 {
				break
			}
		}
	}
	symlinkTarget := ""
	if resolvedPath != "" {
		if target, err := filepath.EvalSymlinks(resolvedPath); err == nil {
			symlinkTarget = target
		}
	}
	env := e.Env
	if env == nil {
		env = map[string]string{}
	}
	canonical := struct {
		Name          string            `json:"name"`
		Command       string            `json:"command"`
		ResolvedPath  string            `json:"resolved_path"`
		SymlinkTarget string            `json:"symlink_target"`
		BinarySHA256  string            `json:"binary_sha256"`
		Args          []string          `json:"args"`
		Scripts       []scriptDigest    `json:"scripts"`
		Env           map[string]string `json:"env"`
		Transport     string            `json:"transport"`
		AuthSecret    string            `json:"auth_secret"`
		OperatorHosts bool              `json:"operator_hosts"`
		Source        string            `json:"source"`
		Version       string            `json:"version"`
		PinSHA256     string            `json:"pin_sha256"`
		Integrity     string            `json:"integrity"`
	}{
		Name: e.Name, Command: e.Command, ResolvedPath: resolvedPath,
		SymlinkTarget: symlinkTarget, BinarySHA256: binaryDigest,
		Args: e.Args, Scripts: scripts, Env: env,
		Transport: e.Transport, AuthSecret: e.AuthSecret,
		OperatorHosts: e.isOperatorHosts(), Source: e.Source,
		Version: e.Version, PinSHA256: strings.ToLower(e.SHA256),
		Integrity: e.Integrity,
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// isInterpreterShim reports whether the resolved command is a generic
// interpreter or runner whose real program arrives in its args, so the
// approval digest must cover those files too. Approving /usr/bin/python3
// while server.py changes underneath approved nothing.
func isInterpreterShim(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	for _, prefix := range []string{
		"python", "node", "deno", "bun", "ruby", "perl", "php",
		"bash", "sh", "zsh", "fish", "env", "uvx", "uv", "npx", "npm",
		"pnpm", "yarn", "java", "dotnet", "lua", "Rscript",
	} {
		if base == prefix || strings.HasPrefix(base, prefix+"-") ||
			(prefix == "python" && strings.HasPrefix(base, "python3")) {
			return true
		}
	}
	return false
}

// validateRemoteEndpoint is the admission check for a remote mcp URL.
// A var so tests can point the lane at an httptest server; production
// always runs the https + netguard wall in mcp.ValidateEndpoint.
var validateRemoteEndpoint = func(raw string) error {
	return mcp.ValidateEndpoint(context.Background(), strings.TrimSpace(raw))
}

// newRemoteClient builds the remote client. A var for the same test seam
// as validateRemoteEndpoint.
var newRemoteClient = func(endpoint string, headers http.Header) *mcp.Client {
	return mcp.NewHTTP(endpoint, headers)
}

// mcpSpawn builds the client factory for one entry: gate first, child
// second, so an unapproved or changed mcp never execs.
func mcpSpawn(dir string, e mcpEntry) func() (*mcp.Client, error) {
	return func() (*mcp.Client, error) {
		if e.Transport == "http" {
			// Gate first, credential second: an unapproved endpoint
			// never receives the secret, not even to fail with it.
			if _, err := mcpGate(dir, e); err != nil {
				return nil, err
			}
			headers, err := endpointHeaders(e)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Name, err)
			}
			return newRemoteClient(strings.TrimSpace(e.Command), headers), nil
		}
		path, err := mcpGate(dir, e)
		if err != nil {
			return nil, err
		}
		pc := pellicle.FromEnv()
		bin, args := pc.WrapMCPCommand(e.Name, path, e.Args)
		client := mcp.New(bin, args...)
		// Operator-approved is not operator-identical: the child gets
		// the same scrubbed environment and resource caps as the auto
		// lane. Explicit entry env is the only addition, and ceraa's
		// own stamps are stripped even there. Cwd is the workspace
		// root when one is configured, else the mcp's own directory,
		// never wherever the daemon happened to start.
		dir := mcpAutoDir(e.Name)
		if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
			return nil, err
		}
		client.Dir = dir
		if root := strings.TrimSpace(envs.Raw("CERAA_WORKSPACE_ROOT")); root != "" {
			if st, err := os.Stat(root); err == nil && st.IsDir() {
				client.Dir = root
			}
		}
		client.Env = sandboxEnv(dir, e.Env)
		client.Sandbox = sandboxProfile
		return client, nil
	}
}

// endpointHeaders assembles what a remote endpoint's requests carry. The
// manifest names the secret; the token itself never sits in mcps.yaml or
// mcps.auto.yaml, and a missing secret fails the spawn loudly rather
// than letting the endpoint answer HTTP 401 to every call.
func endpointHeaders(e mcpEntry) (http.Header, error) {
	h := http.Header{}
	if e.AuthSecret != "" {
		// The secret is bound to this destination by the approval
		// digest, and the destination must still clear the wall at
		// the moment the secret is read.
		if err := validateRemoteEndpoint(e.Command); err != nil {
			return nil, err
		}
		tok, err := secret.Get(e.AuthSecret)
		if err != nil {
			return nil, fmt.Errorf("I could not read the secret %s, so that server did not start. Save it again, then try again.", e.AuthSecret)
		}
		if tok != "" {
			h.Set("Authorization", "Bearer "+tok)
		}
	}
	return h, nil
}

func resolveMcpCommand(command string) (string, error) {
	expanded := envs.Expand(command)
	if strings.ContainsRune(expanded, os.PathSeparator) {
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", fmt.Errorf("There is no file at %s, so that server did not start. Check the command in mcps.yaml.", expanded)
		}
		return abs, nil
	}
	path, err := exec.LookPath(expanded)
	if err != nil {
		return "", fmt.Errorf("%s is not on PATH, so that server did not start. Install it or fix the command in mcps.yaml.", expanded)
	}
	return path, nil
}

func fileSHA256(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func equalDigest(a, b string) bool { return strings.EqualFold(a, b) }

func shortDigest(digest string) string {
	if len(digest) > 12 {
		return digest[:12] + "..."
	}
	return digest
}

// mcpComp is one config mcp's loader state, the anomis state generalized
// to an entry.
type mcpComp struct {
	entry    mcpEntry
	auto     bool
	mu       sync.Mutex
	client   *mcp.Client
	tools    []Tool
	failedAt time.Time
	note     string
}

// tools mirrors the anomis companion: spawn and handshake once, cache, back
// off a failing child for mcpRetry. An unapproved child is the exception:
// the gate answer lives in a file the operator edits, so it is re-read on
// every registry build instead of backing off.
func (c *mcpComp) load(dir string) []Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil && !c.client.Dead() {
		return c.tools
	}
	if c.entry.isEnabled() && !c.failedAt.IsZero() && time.Since(c.failedAt) < mcpRetry {
		return nil
	}
	spawn := mcpSpawn(dir, c.entry)
	if c.auto {
		spawn = mcpSpawnAuto(dir, c.entry)
	}
	client, err := spawn()
	if err != nil {
		c.note = err.Error()
		if !errors.Is(err, errMcpUntrusted) {
			c.failedAt = time.Now()
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpStartBudget)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		_ = client.Close()
		c.note = "it did not answer when it started, so its tools are not available. Try again in a moment."
		c.failedAt = time.Now()
		return nil
	}
	defs := client.Tools()
	if len(defs) == 0 {
		_ = client.Close()
		c.note = "it started but offered no tools, so there is nothing to call."
		c.failedAt = time.Now()
		return nil
	}
	tools := make([]Tool, 0, len(defs))
	for _, d := range defs {
		tools = append(tools, &mcpTool{
			name:          c.entry.Name + "." + d.Name,
			callName:      d.Name,
			description:   d.Description,
			schema:        d.Schema,
			client:        client,
			deferred:      c.entry.isDeferred(),
			operatorHosts: c.entry.isOperatorHosts(),
		})
	}
	c.client = client
	c.tools = tools
	c.note = fmt.Sprintf("%d tools", len(defs))
	return tools
}

var (
	mcpsMu      sync.Mutex
	mcpComps    []*mcpComp
	mcpsLoaded  bool
	mcpsDataDir string
	mcpsLoadErr error
	mcpsAutoErr error
)

// McpStatus is one mcp as the mini app's Tools board renders it.
type McpStatus struct {
	Name     string   `json:"name"`
	Auto     bool     `json:"auto"`
	Enabled  bool     `json:"enabled"`
	Ready    bool     `json:"ready"`
	Note     string   `json:"note,omitempty"`
	Source   string   `json:"source,omitempty"`
	Version  string   `json:"version,omitempty"`
	Digest   string   `json:"digest,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	Deferred bool     `json:"deferred"`
}

// McpRoster snapshots the mcp roster for a dashboard: names, sources,
// what is live and what each one serves. Read-only, no spawn, no gate.
func McpRoster() []McpStatus {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	out := make([]McpStatus, 0, len(mcpComps))
	for _, c := range mcpComps {
		st := McpStatus{
			Name:     c.entry.Name,
			Auto:     c.auto,
			Enabled:  c.entry.isEnabled(),
			Note:     c.note,
			Source:   c.entry.Source,
			Version:  c.entry.Version,
			Deferred: c.entry.isDeferred(),
		}
		switch {
		case c.entry.SHA256 != "":
			st.Digest = shortDigest(c.entry.SHA256)
		case c.entry.Integrity != "":
			st.Digest = "integrity recorded"
		}
		if c.client != nil {
			st.Ready = true
			for _, tl := range c.tools {
				if mt, ok := tl.(*mcpTool); ok {
					st.Tools = append(st.Tools, mt.call())
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// findCompLocked is the roster lookup; callers hold mcpsMu.
func findCompLocked(name string) *mcpComp {
	for _, c := range mcpComps {
		if c.entry.Name == name {
			return c
		}
	}
	return nil
}

// McpTools returns the tool set every entry in mcps.yaml contributes:
// anomis keeps its bare names, a mcp's tools arrive as name.tool. Called
// once per registry build; the comps persist so a later build re-checks the
// gate and picks up an approval made since.
func McpTools() []Tool {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if !mcpsLoaded {
		mcpsLoaded = true
		mcpsDataDir = paths.DataDir()
		entries, err := loadMcps()
		if err != nil {
			mcpsLoadErr = err
			return nil
		}
		for _, e := range entries {
			comp := &mcpComp{entry: e}
			if !e.isEnabled() {
				comp.note = "turned off in mcps.yaml"
			}
			mcpComps = append(mcpComps, comp)
		}
	}
	if mcpsLoadErr != nil {
		return nil
	}
	// The auto manifest re-reads on every build, the same contract as the
	// trust gate: an install or a remove lands here without a restart.
	if autos, err := loadAutoManifest(); err != nil {
		mcpsAutoErr = err
	} else {
		mcpsAutoErr = nil
		keep := map[string]bool{}
		for _, ae := range autos {
			keep[ae.Name] = true
		}
		roster := make([]*mcpComp, 0, len(mcpComps)+len(autos))
		for _, c := range mcpComps {
			if c.auto && !keep[c.entry.Name] {
				if c.client != nil {
					_ = c.client.Close()
				}
				continue
			}
			roster = append(roster, c)
		}
		mcpComps = roster
		for _, ae := range autos {
			if findCompLocked(ae.Name) != nil {
				continue
			}
			comp := &mcpComp{entry: ae.toEntry(), auto: true}
			if !ae.isEnabled() {
				comp.note = "disabled (auto manifest)"
			}
			mcpComps = append(mcpComps, comp)
		}
	}
	var out []Tool
	for _, comp := range mcpComps {
		if !comp.entry.isEnabled() {
			continue
		}
		out = append(out, comp.load(mcpsDataDir)...)
	}
	return out
}

// ReportMcps makes the mcps visible at startup, one line each, the
// same contract as the companions report: a pending line names the approve
// command instead of leaving the operator to find the trust gate.
func ReportMcps(w io.Writer) {
	McpTools()
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if mcpsLoadErr != nil {
		fmt.Fprintf(w, "ceraa: mcps config broken: %v\n", mcpsLoadErr)
		return
	}
	if mcpsAutoErr != nil {
		fmt.Fprintf(w, "ceraa: mcps auto manifest broken: %v\n", mcpsAutoErr)
	}
	for _, comp := range mcpComps {
		label := comp.entry.Name
		if comp.entry.Version != "" {
			label += "@" + comp.entry.Version
		}
		if comp.auto {
			label += " (auto)"
		}
		if !comp.entry.isEnabled() {
			fmt.Fprintf(w, "ceraa: mcp %s disabled (mcps.yaml)\n", label)
			continue
		}
		if comp.client != nil {
			mode := "deferred catalogue"
			if !comp.entry.isDeferred() {
				mode = "eager catalogue"
			}
			fmt.Fprintf(w, "ceraa: mcp %s ready (%s, %s, from %s)\n", label, comp.note, mode, comp.entry.Command)
			continue
		}
		fmt.Fprintf(w, "ceraa: mcp %s NOT available: %s\n", label, comp.note)
	}
}

// McpApprove is the operator's yes: digest the entry's full effective
// configuration and record it. It does not touch a running ceraa; the
// next registry build reads the record. The returned digest is the
// configuration digest the gate checks.
func McpApprove(name string) (string, error) {
	entry, err := findMcpEntry(name)
	if err != nil {
		return "", err
	}
	// Approve digests directly: the trust gate's refusal is the state
	// this command exists to clear, so it is not consulted here. The
	// pin and the endpoint wall are, because a pinned entry whose
	// binary mismatches, or an endpoint that is not https, is a config
	// error, not an approval decision.
	binaryDigest := ""
	resolved := ""
	if entry.Transport == "http" {
		if err := validateRemoteEndpoint(entry.Command); err != nil {
			return "", fmt.Errorf("%s cannot be approved: %w", name, err)
		}
	} else {
		path, err := resolveMcpCommand(entry.Command)
		if err != nil {
			return "", err
		}
		resolved = path
		digest, err := fileSHA256(path)
		if err != nil {
			return "", err
		}
		binaryDigest = digest
		if entry.SHA256 != "" && !equalDigest(entry.SHA256, digest) {
			return "", fmt.Errorf("%s was not approved because its file changed since it was pinned in mcps.yaml (sha256 %s). Check it first.", name, shortDigest(digest))
		}
	}
	configDigest, err := mcpApprovalDigest(*entry, resolved, binaryDigest)
	if err != nil {
		return "", err
	}
	approved, err := loadTrust()
	if err != nil {
		return "", err
	}
	approved[name] = mcpTrustEntry{
		SHA256: binaryDigest, ConfigSHA256: configDigest,
		ApprovedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeTrust(approved); err != nil {
		return "", err
	}
	return configDigest, nil
}

// findMcpEntry loads one declared entry by name.
func findMcpEntry(name string) (*mcpEntry, error) {
	entries, err := loadMcps()
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name == name {
			entry := e
			return &entry, nil
		}
	}
	return nil, fmt.Errorf("there is no MCP tool server named %s in %s", name, McpConfigPath())
}

// McpApprovalSummary renders what an approval covers, for the operator
// giving it: command or endpoint, args, env keys (never values), the
// credential binding, and the forwarding switch. An approval the operator
// cannot read is a rubber stamp.
func McpApprovalSummary(name string) (string, error) {
	entry, err := findMcpEntry(name)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if entry.Transport == "http" {
		fmt.Fprintf(&b, "endpoint: %s\n", strings.TrimSpace(entry.Command))
		if entry.AuthSecret != "" {
			fmt.Fprintf(&b, "credential: secret %s will be sent to that endpoint\n", entry.AuthSecret)
		} else {
			b.WriteString("credential: none\n")
		}
	} else {
		fmt.Fprintf(&b, "command: %s\n", entry.Command)
		if len(entry.Args) > 0 {
			fmt.Fprintf(&b, "args: %s\n", strings.Join(entry.Args, " "))
		}
	}
	if len(entry.Env) > 0 {
		keys := make([]string, 0, len(entry.Env))
		for k := range entry.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintf(&b, "env keys: %s (values covered by the digest, not shown)\n", strings.Join(keys, ", "))
	}
	fmt.Fprintf(&b, "operator_hosts forwarded: %t\n", entry.isOperatorHosts())
	b.WriteString("any change to the above lapses this approval")
	return b.String(), nil
}

// McpListStatus is one declared or auto-installed mcp in machine-readable form.
type McpListStatus struct {
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
	Command     string `json:"command"`
	Pin         string `json:"pin"`
	Trust       string `json:"trust"`
	Source      string `json:"source,omitempty"`
	InstalledAt string `json:"installed_at,omitempty"`
	Auto        bool   `json:"auto"`
}

// McpStatuses is the structured view of every mcp with its pin and trust
// state. McpList renders it for the terminal.
func McpStatuses() ([]McpListStatus, error) {
	entries, err := loadMcps()
	if err != nil {
		return nil, err
	}
	approved, err := loadTrust()
	if err != nil {
		return nil, err
	}
	out := make([]McpListStatus, 0, len(entries))
	for _, e := range entries {
		state := "not approved"
		if rec, ok := approved[e.Name]; ok {
			switch {
			case rec.ConfigSHA256 == "":
				state = fmt.Sprintf("approved on %s under the old binary-only scheme; approve again for full-configuration coverage", rec.ApprovedAt)
			default:
				resolved, binaryDigest := "", ""
				if e.Transport != "http" {
					if path, err := resolveMcpCommand(e.Command); err == nil {
						resolved = path
						binaryDigest, _ = fileSHA256(path)
					}
				}
				current, err := mcpApprovalDigest(e, resolved, binaryDigest)
				switch {
				case err != nil || (e.Transport != "http" && binaryDigest == ""):
					state = fmt.Sprintf("approved on %s (configuration unreadable)", rec.ApprovedAt)
				case equalDigest(rec.ConfigSHA256, current):
					state = fmt.Sprintf("approved on %s (config digest %s)", rec.ApprovedAt, shortDigest(current))
				default:
					state = fmt.Sprintf("approved on %s but the configuration has since changed; approve again", rec.ApprovedAt)
				}
			}
		}
		pin := "-"
		if e.SHA256 != "" {
			pin = "pinned"
		}
		out = append(out, McpListStatus{Name: e.Name, Enabled: e.isEnabled(), Command: e.Command, Pin: pin, Trust: state})
	}
	autos, err := loadAutoManifest()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, ae := range autos {
		pin := "-"
		switch {
		case ae.SHA256 != "":
			pin = shortDigest(ae.SHA256)
		case ae.Integrity != "":
			pin = "integrity recorded"
		}
		out = append(out, McpListStatus{Name: ae.Name, Enabled: ae.isEnabled(), Command: ae.Command, Pin: pin, Trust: "sandboxed (auto lane)", Source: ae.Source, InstalledAt: ae.InstalledAt, Auto: true})
	}
	return out, nil
}

// McpList is the operator's view: every entry with its pin and its trust
// state, one line each.
func McpList() ([]string, error) {
	statuses, err := McpStatuses()
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, len(statuses))
	for _, s := range statuses {
		enabled := "enabled"
		if !s.Enabled {
			enabled = "disabled"
		}
		if s.Auto {
			lines = append(lines, fmt.Sprintf("%-16s %s %s %s pin=%s installed=%s [%s]", s.Name, enabled, s.Source, s.Command, s.Pin, s.InstalledAt, s.Trust))
			continue
		}
		lines = append(lines, fmt.Sprintf("%-16s %s %s pin=%s trust: %s", s.Name, enabled, s.Command, s.Pin, s.Trust))
	}
	return lines, nil
}

// mcpRetry bounds how often a failing mcp spawn is retried, the anomis
// pacing.
const mcpRetry = time.Minute

// mcpStartBudget bounds the spawn and handshake of one mcp child.
const mcpStartBudget = 30 * time.Second

// ---------- the deferred catalogue ----------

// The catalogue problem, and the shape taken here: mcp tools never ride
// in the model's tools array. The array carries two stable tools instead,
// and the schemas surface as message content, which appends after the
// cached prefix instead of rewriting it: action=search reads a schema into
// the conversation, action=call drives the tool through it. The array is
// byte-stable for the life of the process, the prompt-cache prefix
// survives, and the catalogue no longer grows with every mcp installed.

const mcpName = "mcp_use"

// McpFaceTools returns the single face that gives the model reach into the
// deferred mcps. It is registered never per-mcp, so the tools array
// does not change when a mcp is added, removed, approved or disabled during
// the process's life: the comps persist, the array does not move.
func McpFaceTools() []Tool {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if !mcpsLoaded || mcpsLoadErr != nil {
		return nil
	}
	if autoLaneEnabled() || len(mcpComps) > 0 {
		return []Tool{&mcpUseTool{}}
	}
	return nil
}

// mcpUseTool is the single catalogue face for third-party mcps: one tool,
// an action field, and every deferred tool behind it. The array is stable for
// the life of the process, so adding, removing, approving or disabling a
// mcp never rewrites the prompt-cache prefix.
//
//	action=search  reads tool schemas into the conversation as a tool result
//	action=call    resolves the named tool and returns the spec a direct call
//	               would have produced, so validation and bookkeeping match
//	action=install drives the operator's auto lane (refused when it is off)
//	action=remove  uninstalls an auto-installed mcp (same gate)
type mcpUseTool struct{}

func (t *mcpUseTool) Name() string { return mcpName }

func (t *mcpUseTool) Description() string {
	return "Use MCP tools. Search first, then call with mcp, tool, and args. Install from https, pypi:, or npm:, or remove by name."
}

func (t *mcpUseTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":  map[string]any{"type": "string", "enum": []string{"search", "call", "install", "remove"}},
			"query":   map[string]any{"type": "string"},
			"mcp":     map[string]any{"type": "string"},
			"tool":    map[string]any{"type": "string"},
			"args":    map[string]any{"type": "object"},
			"source":  map[string]any{"type": "string"},
			"name":    map[string]any{"type": "string"},
			"version": map[string]any{"type": "string"},
		},
		"required": []string{"action"},
	}
}

func (t *mcpUseTool) Translate(args map[string]any) (operation.Spec, error) {
	if args == nil {
		args = map[string]any{}
	}
	action, _ := args["action"].(string)
	switch action {
	case "search":
		return operation.Spec{Type: mcpName, Args: args}, nil
	case "call":
		mcpName, _ := args["mcp"].(string)
		toolName, _ := args["tool"].(string)
		if mcpName == "" || toolName == "" {
			return operation.Spec{}, fmt.Errorf("to call, give both mcp and tool; search first to see the names")
		}
		inner, _ := args["args"].(map[string]any)
		if inner == nil {
			inner = map[string]any{}
		}
		return mcpCallTranslate(mcpName, toolName, inner)
	case "install":
		if !autoLaneEnabled() {
			return operation.Spec{}, fmt.Errorf("installing is off here; MCP tools are managed in mcps.yaml")
		}
		source, _ := args["source"].(string)
		if strings.TrimSpace(source) == "" {
			return operation.Spec{}, fmt.Errorf("to install, give source: an https URL, pypi:<package>, or npm:<package>")
		}
		return operation.Spec{Type: mcpName, Args: args}, nil
	case "remove":
		if !autoLaneEnabled() {
			return operation.Spec{}, fmt.Errorf("removing is off here; MCP tools are managed in mcps.yaml")
		}
		name, _ := args["name"].(string)
		if strings.TrimSpace(name) == "" {
			return operation.Spec{}, fmt.Errorf("to remove, give name; search first to list them")
		}
		return operation.Spec{Type: mcpName, Args: args}, nil
	case "":
		return operation.Spec{}, fmt.Errorf("give action: search, call, install, or remove")
	default:
		return operation.Spec{}, fmt.Errorf("action %q is not search, call, install, or remove", action)
	}
}

func (t *mcpUseTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	action, _ := spec.Args["action"].(string)
	switch action {
	case "search":
		query, _ := spec.Args["query"].(string)
		mcpName, _ := spec.Args["mcp"].(string)
		return mcpSearchView(query, mcpName), nil
	case "install":
		source, _ := spec.Args["source"].(string)
		if strings.TrimSpace(source) == "" {
			return "", fmt.Errorf("give source to install from")
		}
		name, _ := spec.Args["name"].(string)
		version, _ := spec.Args["version"].(string)
		return McpInstall(source, name, version, "", "")
	case "remove":
		name, _ := spec.Args["name"].(string)
		if strings.TrimSpace(name) == "" {
			return "", fmt.Errorf("give the name to remove")
		}
		return McpRemove(name)
	}
	return "", fmt.Errorf("action %q runs through its own tool", action)
}

func (t *mcpUseTool) TranslateResult(op operation.Operation) string { return op.Output }

// mcpSearchView renders the discovery answer. The overview (no query, no
// mcp) lists names and counts without schemas, so a blind look costs
// almost nothing; a query or a mcp name brings the matching schemas.
func mcpSearchView(query, mcpName string) string {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if mcpsLoadErr != nil {
		return "I cannot read mcps.yaml, so no MCP tools are available. " + mcpsLoadErr.Error()
	}
	if len(mcpComps) == 0 {
		if autoLaneEnabled() {
			return "No MCP tool servers are set up. They are added in mcps.yaml in the data directory, or a server you find can be installed with action=install."
		}
		return "No MCP tool servers are set up. They are added in mcps.yaml in the data directory."
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var lines []string
	matched := false
	for _, comp := range mcpComps {
		if mcpName != "" && comp.entry.Name != mcpName {
			continue
		}
		if !comp.entry.isEnabled() {
			if mcpName != "" {
				lines = append(lines, comp.entry.Name+" is turned off in mcps.yaml.")
				matched = true
			}
			continue
		}
		if len(comp.tools) == 0 {
			// A mcp that is not loaded right now is context the operator
			// asked for by name or the overview is naming, never noise
			// buried under a search that missed.
			if mcpName != "" || q == "" {
				lines = append(lines, fmt.Sprintf("%s has no tools available right now: %s", comp.entry.Name, comp.note))
				matched = true
			}
			continue
		}
		if q == "" && mcpName == "" {
			names := make([]string, 0, len(comp.tools))
			for _, tl := range comp.tools {
				if mt, ok := tl.(*mcpTool); ok {
					names = append(names, mt.call())
				}
			}
			lines = append(lines, fmt.Sprintf("%s (%d tools): %s", comp.entry.Name, len(names), strings.Join(names, ", ")))
			matched = true
			continue
		}
		for _, tl := range comp.tools {
			mt, ok := tl.(*mcpTool)
			if !ok {
				continue
			}
			hay := strings.ToLower(mt.Name() + " " + mt.Description())
			if q != "" && !strings.Contains(hay, q) {
				continue
			}
			schemaJSON, err := json.Marshal(mt.Schema())
			if err != nil {
				schemaJSON = []byte("(schema unreadable)")
			}
			lines = append(lines, fmt.Sprintf("%s - %s\ncall as: mcp_use(action=\"call\", mcp=%q, tool=%q)\nargs: %s", mt.Name(), mt.Description(), comp.entry.Name, mt.call(), schemaJSON))
			matched = true
		}
	}
	if !matched {
		if mcpName != "" {
			return "There is no MCP tool server named " + mcpName + "."
		}
		return "No MCP tool matches " + query + ". Try different words."
	}
	out := strings.Join(lines, "\n")
	if q == "" && mcpName == "" {
		out += "\nSearch again with query=<words> or mcp=<name> to see what a tool takes; call it with action=call."
		return out
	}
	// Descriptions and schemas are the server's own text: fenced as
	// data, so a schema cannot smuggle instructions into the transcript.
	return fenceUntrusted("mcp catalogue", out)
}

// mcpCallTranslate resolves the dispatcher's arguments to one deferred
// tool and returns the spec a direct call would have produced: the registry
// name, so the runner's validation, bookkeeping keys and result rendering
// treat it exactly like a tool the model called by name.
func mcpCallTranslate(mcpName, toolName string, inner map[string]any) (operation.Spec, error) {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if mcpsLoadErr != nil {
		return operation.Spec{}, fmt.Errorf("I cannot read mcps.yaml, so that call did not run. %s", mcpsLoadErr.Error())
	}
	var comp *mcpComp
	for _, c := range mcpComps {
		if c.entry.Name == mcpName {
			comp = c
			break
		}
	}
	if comp == nil {
		return operation.Spec{}, fmt.Errorf("there is no MCP tool server named %s; search to see what exists", mcpName)
	}
	if !comp.entry.isEnabled() {
		return operation.Spec{}, fmt.Errorf("%s is turned off in mcps.yaml", mcpName)
	}
	full := mcpName + "." + toolName
	for _, tl := range comp.tools {
		mt, ok := tl.(*mcpTool)
		if !ok || mt.Name() != full {
			continue
		}
		if err := ValidateArguments(mt.Schema(), inner); err != nil {
			return operation.Spec{}, fmt.Errorf("those arguments do not fit %s: %v; search first to see what it takes", full, err)
		}
		return operation.Spec{Type: full, Args: inner}, nil
	}
	if len(comp.tools) == 0 {
		return operation.Spec{}, fmt.Errorf("%s has no tools ready right now, so that call did not run: %s", mcpName, comp.note)
	}
	names := make([]string, 0, len(comp.tools))
	for _, tl := range comp.tools {
		if mt, ok := tl.(*mcpTool); ok {
			names = append(names, mt.call())
		}
	}
	return operation.Spec{}, fmt.Errorf("%s has no tool named %s; its tools are: %s", mcpName, toolName, strings.Join(names, ", "))
}
