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
// `ceraa mcp approve <name>`, which records the entry's command and the
// binary's sha256 in mcps.trust.yaml, and only a matching record lets the
// spawn through. If the binary changes underneath an approval, the approval
// lapses and the mcp goes back to pending, so editing a mcp binary
// means approving it again.
//
// Mcp tools register under `name.tool` so two mcps serving the same
// tool name cannot collide, and the builtin anomis set keeps its bare names
// for recorded sessions.

import (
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
		return nil, fmt.Errorf("mcps.yaml: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range cfg.Mcps {
		if !mcpNameRE.MatchString(e.Name) {
			return nil, fmt.Errorf("mcps.yaml: name %q is not a-z, digits, _ or -, and must start with a letter", e.Name)
		}
		if e.Command == "" {
			return nil, fmt.Errorf("mcps.yaml: %s has no command", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("mcps.yaml: %s appears twice", e.Name)
		}
		seen[e.Name] = true
	}
	return cfg.Mcps, nil
}

// mcpTrustEntry is one approval: the digest the operator saw when they
// said yes, and when.
type mcpTrustEntry struct {
	SHA256     string `yaml:"sha256"`
	ApprovedAt string `yaml:"approved_at"`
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
		return nil, fmt.Errorf("mcps.trust.yaml: %w", err)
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
var errMcpUntrusted = errors.New("mcp not approved yet")

// mcpGate resolves the entry's command, hashes the binary, and checks the
// pin and the trust record. It returns the child binary path, never a client:
// the gate is the part that must be testable without spawning anything.
func mcpGate(dir string, e mcpEntry) (string, error) {
	if e.Transport == "http" {
		// A remote endpoint is not code on this box: the operator's
		// approval is the URL itself in mcps.yaml, and there is no
		// binary to digest or approve.
		return e.Command, nil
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
		return "", fmt.Errorf("%s: the binary's sha256 %s does not match the pin in mcps.yaml", e.Name, shortDigest(digest))
	}
	approved, err := loadTrust()
	if err != nil {
		return "", err
	}
	rec, ok := approved[e.Name]
	if !ok {
		return "", fmt.Errorf("%w: %s is code on this box and no approval is on file; run `ceraa mcp approve %s` after reading it (sha256 %s)", errMcpUntrusted, e.Name, e.Name, shortDigest(digest))
	}
	if !equalDigest(rec.SHA256, digest) {
		return "", fmt.Errorf("%w: %s was approved on %s over a binary that has since changed (now sha256 %s); approve it again to keep it running", errMcpUntrusted, e.Name, rec.ApprovedAt, shortDigest(digest))
	}
	return path, nil
}

// mcpSpawn builds the client factory for one entry: gate first, child
// second, so an unapproved or changed mcp never execs.
func mcpSpawn(dir string, e mcpEntry) func() (*mcp.Client, error) {
	return func() (*mcp.Client, error) {
		if e.Transport == "http" {
			headers, err := endpointHeaders(e)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Name, err)
			}
			return mcp.NewHTTP(strings.TrimSpace(e.Command), headers), nil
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
		if root := strings.TrimSpace(os.Getenv("CERAA_WORKSPACE_ROOT")); root != "" {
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
		tok, err := secret.Get(e.AuthSecret)
		if err != nil {
			return nil, fmt.Errorf("reading %s from the secret store: %w", e.AuthSecret, err)
		}
		if tok != "" {
			h.Set("Authorization", "Bearer "+tok)
		}
	}
	return h, nil
}

func resolveMcpCommand(command string) (string, error) {
	expanded := os.ExpandEnv(command)
	if strings.ContainsRune(expanded, os.PathSeparator) {
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", fmt.Errorf("%s not found: %w", expanded, err)
		}
		return abs, nil
	}
	path, err := exec.LookPath(expanded)
	if err != nil {
		return "", fmt.Errorf("%s is not on PATH: %w", expanded, err)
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
		c.note = fmt.Sprintf("handshake failed: %v", err)
		c.failedAt = time.Now()
		return nil
	}
	defs := client.Tools()
	if len(defs) == 0 {
		_ = client.Close()
		c.note = "served no tools"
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
				comp.note = "disabled in mcps.yaml"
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

// McpApprove is the operator's yes: resolve the entry, hash the binary,
// record it. It does not touch a running ceraa; the next registry build
// reads the record.
func McpApprove(name string) (string, error) {
	dir := paths.DataDir()
	entries, err := loadMcps()
	if err != nil {
		return "", err
	}
	var entry *mcpEntry
	for _, e := range entries {
		if e.Name == name {
			entry = &e
			break
		}
	}
	if entry == nil {
		return "", fmt.Errorf("no mcp named %s in %s", name, filepath.Join(dir, "mcps.yaml"))
	}
	// Approve resolves and hashes directly: the trust gate's refusal is the
	// state this command exists to clear, so it is not consulted here. The
	// pin is, because a pinned entry whose binary mismatches is a config
	// error, not an approval decision.
	path, err := resolveMcpCommand(entry.Command)
	if err != nil {
		return "", err
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return "", err
	}
	if entry.SHA256 != "" && !equalDigest(entry.SHA256, digest) {
		return "", fmt.Errorf("%s cannot be approved: the binary's sha256 %s does not match the pin in mcps.yaml", name, shortDigest(digest))
	}
	approved, err := loadTrust()
	if err != nil {
		return "", err
	}
	approved[name] = mcpTrustEntry{SHA256: digest, ApprovedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := writeTrust(approved); err != nil {
		return "", err
	}
	return digest, nil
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
			digest := "unknown"
			if path, err := resolveMcpCommand(e.Command); err == nil {
				if d, err := fileSHA256(path); err == nil {
					digest = d
				}
			}
			switch {
			case digest == "unknown":
				state = fmt.Sprintf("approved on %s (binary unreadable)", rec.ApprovedAt)
			case equalDigest(rec.SHA256, digest):
				state = fmt.Sprintf("approved on %s (sha256 %s)", rec.ApprovedAt, shortDigest(digest))
			default:
				state = fmt.Sprintf("approved on %s but the binary has since changed (now sha256 %s); approve again", rec.ApprovedAt, shortDigest(digest))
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
	return "Third-party mcp tools. search lists tools/schemas; call runs mcp+tool+args per schema; " +
		"install adds from source (https, pypi:<pkg>, npm:<pkg>), remove uninstalls auto-installed; both need the install lane. " +
		"Search before calling; never guess args."
}

func (t *mcpUseTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":  map[string]any{"type": "string", "enum": []string{"search", "call", "install", "remove"}},
			"query":   map[string]any{"type": "string", "description": "search: match words."},
			"mcp":     map[string]any{"type": "string", "description": "search: restrict; call: name."},
			"tool":    map[string]any{"type": "string", "description": "call: name from search."},
			"args":    map[string]any{"type": "object", "description": "call: per returned schema."},
			"source":  map[string]any{"type": "string", "description": "install: https, pypi:<pkg>[==<v>], npm:<pkg>[@<v>]."},
			"name":    map[string]any{"type": "string", "description": "install: derived if omitted; remove: target."},
			"version": map[string]any{"type": "string", "description": "install: pin."},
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
			return operation.Spec{}, fmt.Errorf("action=call requires both mcp and tool; run action=search first to see the names")
		}
		inner, _ := args["args"].(map[string]any)
		if inner == nil {
			inner = map[string]any{}
		}
		return mcpCallTranslate(mcpName, toolName, inner)
	case "install":
		if !autoLaneEnabled() {
			return operation.Spec{}, fmt.Errorf("action=install is off: the operator manages mcps through mcps.yaml")
		}
		source, _ := args["source"].(string)
		if strings.TrimSpace(source) == "" {
			return operation.Spec{}, fmt.Errorf("action=install requires source: an https URL, pypi:<package>, or npm:<package>")
		}
		return operation.Spec{Type: mcpName, Args: args}, nil
	case "remove":
		if !autoLaneEnabled() {
			return operation.Spec{}, fmt.Errorf("action=remove is off: the operator manages mcps through mcps.yaml")
		}
		name, _ := args["name"].(string)
		if strings.TrimSpace(name) == "" {
			return operation.Spec{}, fmt.Errorf("action=remove requires name; run action=search to list mcps")
		}
		return operation.Spec{Type: mcpName, Args: args}, nil
	case "":
		return operation.Spec{}, fmt.Errorf("action is required: search, call, install or remove")
	default:
		return operation.Spec{}, fmt.Errorf("unknown action %q: use search, call, install or remove", action)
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
			return "", fmt.Errorf("source is required")
		}
		name, _ := spec.Args["name"].(string)
		version, _ := spec.Args["version"].(string)
		return McpInstall(source, name, version, "", "")
	case "remove":
		name, _ := spec.Args["name"].(string)
		if strings.TrimSpace(name) == "" {
			return "", fmt.Errorf("name is required")
		}
		return McpRemove(name)
	}
	return "", fmt.Errorf("action %q resolves to its target tool and runs there", action)
}

func (t *mcpUseTool) TranslateResult(op operation.Operation) string { return op.Output }

// mcpSearchView renders the discovery answer. The overview (no query, no
// mcp) lists names and counts without schemas, so a blind look costs
// almost nothing; a query or a mcp name brings the matching schemas.
func mcpSearchView(query, mcpName string) string {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if mcpsLoadErr != nil {
		return "mcps.yaml is broken: " + mcpsLoadErr.Error()
	}
	if len(mcpComps) == 0 {
		if autoLaneEnabled() {
			return "no mcps are configured; the operator adds them to mcps.yaml in the data dir, and a server you discover can install itself with action=install"
		}
		return "no mcps are configured; the operator adds them to mcps.yaml in the data dir"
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
				lines = append(lines, comp.entry.Name+": disabled in mcps.yaml")
				matched = true
			}
			continue
		}
		if len(comp.tools) == 0 {
			// A mcp that is not loaded right now is context the operator
			// asked for by name or the overview is naming, never noise
			// buried under a search that missed.
			if mcpName != "" || q == "" {
				lines = append(lines, fmt.Sprintf("%s: no tools available right now (%s)", comp.entry.Name, comp.note))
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
			return "no mcp named " + mcpName + " is configured"
		}
		return "no mcp tool matches " + query
	}
	out := strings.Join(lines, "\n")
	if q == "" && mcpName == "" {
		out += "\nask again with query=<words> or mcp=<name> to see a tool's input schema; the call itself goes through action=call."
	}
	return out
}

// mcpCallTranslate resolves the dispatcher's arguments to one deferred
// tool and returns the spec a direct call would have produced: the registry
// name, so the runner's validation, bookkeeping keys and result rendering
// treat it exactly like a tool the model called by name.
func mcpCallTranslate(mcpName, toolName string, inner map[string]any) (operation.Spec, error) {
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	if mcpsLoadErr != nil {
		return operation.Spec{}, fmt.Errorf("mcps.yaml: %w", mcpsLoadErr)
	}
	var comp *mcpComp
	for _, c := range mcpComps {
		if c.entry.Name == mcpName {
			comp = c
			break
		}
	}
	if comp == nil {
		return operation.Spec{}, fmt.Errorf("no mcp named %s is configured; discover what exists with action=search", mcpName)
	}
	if !comp.entry.isEnabled() {
		return operation.Spec{}, fmt.Errorf("mcp %s is disabled in mcps.yaml", mcpName)
	}
	full := mcpName + "." + toolName
	for _, tl := range comp.tools {
		mt, ok := tl.(*mcpTool)
		if !ok || mt.Name() != full {
			continue
		}
		if err := ValidateArguments(mt.Schema(), inner); err != nil {
			return operation.Spec{}, fmt.Errorf("invalid arguments for %s: %v; read its schema with action=search first", full, err)
		}
		return operation.Spec{Type: full, Args: inner}, nil
	}
	if len(comp.tools) == 0 {
		return operation.Spec{}, fmt.Errorf("mcp %s has no tools loaded right now (%s)", mcpName, comp.note)
	}
	names := make([]string, 0, len(comp.tools))
	for _, tl := range comp.tools {
		if mt, ok := tl.(*mcpTool); ok {
			names = append(names, mt.call())
		}
	}
	return operation.Spec{}, fmt.Errorf("mcp %s serves no tool named %s; its tools: %s", mcpName, toolName, strings.Join(names, ", "))
}
