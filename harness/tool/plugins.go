package tool

// plugins.go: third-party plugins as config-driven mcp companions. The
// anomis companion is pinned and provisioned by ceraa itself; a plugin is a
// server the operator points ceraa at by hand, in plugins.yaml in the data
// dir, and ceraa spawns it, speaks the same protocol, and registers whatever
// tools it serves. The loop is the anomis loop generalized: one child per
// entry, one client each, the same mcpTool adapter.
//
// The difference is trust. A plugin is code on this box running with ceraa's
// privileges, and nothing in the config says the operator has read it. So a
// plugin's first spawn waits for an explicit yes: the operator runs
// `ceraa plugin approve <name>`, which records the entry's command and the
// binary's sha256 in plugins.trust.yaml, and only a matching record lets the
// spawn through. If the binary changes underneath an approval, the approval
// lapses and the plugin goes back to pending, so editing a plugin binary
// means approving it again.
//
// Plugin tools register under `name.tool` so two plugins serving the same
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
)

// pluginEntry is one third-party plugin as the operator writes it in
// plugins.yaml under the `plugins` key.
type pluginEntry struct {
	Name     string            `yaml:"name"`
	Command  string            `yaml:"command"`
	Args     []string          `yaml:"args"`
	Version  string            `yaml:"version"`
	SHA256   string            `yaml:"sha256"`
	Env      map[string]string `yaml:"env"`
	Enabled  *bool             `yaml:"enabled"`
	Deferred *bool             `yaml:"deferred"`
}

func (e pluginEntry) isEnabled() bool { return e.Enabled == nil || *e.Enabled }

// isDeferred defaults true: a third-party plugin's schemas stay out of the
// model's tools array, so the catalogue does not grow with every plugin
// installed and the array the model sees stays byte-stable across the
// session, which is what keeps the prompt-cache prefix alive. An operator
// who wants a plugin's tools riding in the catalogue the old way marks the
// entry `deferred: false`.
func (e pluginEntry) isDeferred() bool { return e.Deferred == nil || *e.Deferred }

// pluginNameRE keeps a plugin's name filesystem- and registry-safe: it
// becomes both a key in the trust file and the prefix of every tool name the
// registry hands the model.
var pluginNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// PluginConfigPath is where the operator declares plugins.
func PluginConfigPath() string { return filepath.Join(paths.DataDir(), "plugins.yaml") }

// PluginTrustPath is where `ceraa plugin approve` records the yes.
func PluginTrustPath() string { return filepath.Join(paths.DataDir(), "plugins.trust.yaml") }

func loadPlugins(path string) ([]pluginEntry, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Plugins []pluginEntry `yaml:"plugins"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("plugins.yaml: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range cfg.Plugins {
		if !pluginNameRE.MatchString(e.Name) {
			return nil, fmt.Errorf("plugins.yaml: name %q is not a-z, digits, _ or -, and must start with a letter", e.Name)
		}
		if e.Command == "" {
			return nil, fmt.Errorf("plugins.yaml: %s has no command", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("plugins.yaml: %s appears twice", e.Name)
		}
		seen[e.Name] = true
	}
	return cfg.Plugins, nil
}

// pluginTrustEntry is one approval: the digest the operator saw when they
// said yes, and when.
type pluginTrustEntry struct {
	SHA256     string `yaml:"sha256"`
	ApprovedAt string `yaml:"approved_at"`
}

func loadTrust(path string) (map[string]pluginTrustEntry, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]pluginTrustEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	var tf struct {
		Approved map[string]pluginTrustEntry `yaml:"approved"`
	}
	if err := yaml.Unmarshal(raw, &tf); err != nil {
		return nil, fmt.Errorf("plugins.trust.yaml: %w", err)
	}
	if tf.Approved == nil {
		tf.Approved = map[string]pluginTrustEntry{}
	}
	return tf.Approved, nil
}

func writeTrust(path string, approved map[string]pluginTrustEntry) error {
	raw, err := yaml.Marshal(struct {
		Approved map[string]pluginTrustEntry `yaml:"approved"`
	}{Approved: approved})
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// errPluginUntrusted marks the gate refusal. The loader keeps re-checking
// these on every registry build instead of backing off: the answer lives in
// the trust file, and an approval should be picked up on the next build,
// not a minute after one.
var errPluginUntrusted = errors.New("plugin not approved yet")

// pluginGate resolves the entry's command, hashes the binary, and checks the
// pin and the trust record. It returns the child binary path, never a client:
// the gate is the part that must be testable without spawning anything.
func pluginGate(dir string, e pluginEntry) (string, error) {
	path, err := resolvePluginCommand(e.Command)
	if err != nil {
		return "", err
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", e.Name, err)
	}
	if e.SHA256 != "" && !equalDigest(e.SHA256, digest) {
		return "", fmt.Errorf("%s: the binary's sha256 %s does not match the pin in plugins.yaml", e.Name, shortDigest(digest))
	}
	approved, err := loadTrust(filepath.Join(dir, "plugins.trust.yaml"))
	if err != nil {
		return "", err
	}
	rec, ok := approved[e.Name]
	if !ok {
		return "", fmt.Errorf("%w: %s is code on this box and no approval is on file; run `ceraa plugin approve %s` after reading it (sha256 %s)", errPluginUntrusted, e.Name, e.Name, shortDigest(digest))
	}
	if !equalDigest(rec.SHA256, digest) {
		return "", fmt.Errorf("%w: %s was approved on %s over a binary that has since changed (now sha256 %s); approve it again to keep it running", errPluginUntrusted, e.Name, rec.ApprovedAt, shortDigest(digest))
	}
	return path, nil
}

// pluginSpawn builds the client factory for one entry: gate first, child
// second, so an unapproved or changed plugin never execs.
func pluginSpawn(dir string, e pluginEntry) func() (*mcp.Client, error) {
	return func() (*mcp.Client, error) {
		path, err := pluginGate(dir, e)
		if err != nil {
			return nil, err
		}
		client := mcp.New(path, e.Args...)
		if e.Env != nil {
			env := os.Environ()
			for k, v := range e.Env {
				env = append(env, k+"="+v)
			}
			client.Env = env
		}
		return client, nil
	}
}

func resolvePluginCommand(command string) (string, error) {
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

// pluginComp is one config plugin's loader state, the anomis state generalized
// to an entry.
type pluginComp struct {
	entry    pluginEntry
	mu       sync.Mutex
	client   *mcp.Client
	tools    []Tool
	failedAt time.Time
	note     string
}

// tools mirrors the anomis companion: spawn and handshake once, cache, back
// off a failing child for pluginRetry. An unapproved child is the exception:
// the gate answer lives in a file the operator edits, so it is re-read on
// every registry build instead of backing off.
func (c *pluginComp) load(dir string) []Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		return c.tools
	}
	if c.entry.isEnabled() && !c.failedAt.IsZero() && time.Since(c.failedAt) < pluginRetry {
		return nil
	}
	client, err := pluginSpawn(dir, c.entry)()
	if err != nil {
		c.note = err.Error()
		if !errors.Is(err, errPluginUntrusted) {
			c.failedAt = time.Now()
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), pluginStartBudget)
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
			name:        c.entry.Name + "." + d.Name,
			callName:    d.Name,
			description: d.Description,
			schema:      d.Schema,
			client:      client,
			deferred:    c.entry.isDeferred(),
		})
	}
	c.client = client
	c.tools = tools
	c.note = fmt.Sprintf("%d tools", len(defs))
	return tools
}

var (
	pluginsMu      sync.Mutex
	pluginComps    []*pluginComp
	pluginsLoaded  bool
	pluginsDataDir string
	pluginsLoadErr error
)

// PluginTools returns the tool set every entry in plugins.yaml contributes:
// anomis keeps its bare names, a plugin's tools arrive as name.tool. Called
// once per registry build; the comps persist so a later build re-checks the
// gate and picks up an approval made since.
func PluginTools() []Tool {
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if !pluginsLoaded {
		pluginsLoaded = true
		pluginsDataDir = paths.DataDir()
		entries, err := loadPlugins(filepath.Join(pluginsDataDir, "plugins.yaml"))
		if err != nil {
			pluginsLoadErr = err
			return nil
		}
		for _, e := range entries {
			comp := &pluginComp{entry: e}
			if !e.isEnabled() {
				comp.note = "disabled in plugins.yaml"
			}
			pluginComps = append(pluginComps, comp)
		}
	}
	if pluginsLoadErr != nil {
		return nil
	}
	var out []Tool
	for _, comp := range pluginComps {
		if !comp.entry.isEnabled() {
			continue
		}
		out = append(out, comp.load(pluginsDataDir)...)
	}
	return out
}

// ReportPlugins makes the plugins visible at startup, one line each, the
// same contract as the companions report: a pending line names the approve
// command instead of leaving the operator to find the trust gate.
func ReportPlugins(w io.Writer) {
	PluginTools()
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if pluginsLoadErr != nil {
		fmt.Fprintf(w, "ceraa: plugins config broken: %v\n", pluginsLoadErr)
		return
	}
	for _, comp := range pluginComps {
		label := comp.entry.Name
		if comp.entry.Version != "" {
			label += "@" + comp.entry.Version
		}
		if !comp.entry.isEnabled() {
			fmt.Fprintf(w, "ceraa: plugin %s disabled (plugins.yaml)\n", label)
			continue
		}
		if comp.client != nil {
			mode := "deferred catalogue"
			if !comp.entry.isDeferred() {
				mode = "eager catalogue"
			}
			fmt.Fprintf(w, "ceraa: plugin %s ready (%s, %s, from %s)\n", label, comp.note, mode, comp.entry.Command)
			continue
		}
		fmt.Fprintf(w, "ceraa: plugin %s NOT available: %s\n", label, comp.note)
	}
}

// PluginApprove is the operator's yes: resolve the entry, hash the binary,
// record it. It does not touch a running ceraa; the next registry build
// reads the record.
func PluginApprove(name string) (string, error) {
	dir := paths.DataDir()
	entries, err := loadPlugins(filepath.Join(dir, "plugins.yaml"))
	if err != nil {
		return "", err
	}
	var entry *pluginEntry
	for _, e := range entries {
		if e.Name == name {
			entry = &e
			break
		}
	}
	if entry == nil {
		return "", fmt.Errorf("no plugin named %s in %s", name, filepath.Join(dir, "plugins.yaml"))
	}
	// Approve resolves and hashes directly: the trust gate's refusal is the
	// state this command exists to clear, so it is not consulted here. The
	// pin is, because a pinned entry whose binary mismatches is a config
	// error, not an approval decision.
	path, err := resolvePluginCommand(entry.Command)
	if err != nil {
		return "", err
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return "", err
	}
	if entry.SHA256 != "" && !equalDigest(entry.SHA256, digest) {
		return "", fmt.Errorf("%s cannot be approved: the binary's sha256 %s does not match the pin in plugins.yaml", name, shortDigest(digest))
	}
	trustPath := filepath.Join(dir, "plugins.trust.yaml")
	approved, err := loadTrust(trustPath)
	if err != nil {
		return "", err
	}
	approved[name] = pluginTrustEntry{SHA256: digest, ApprovedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := writeTrust(trustPath, approved); err != nil {
		return "", err
	}
	return digest, nil
}

// PluginList is the operator's view: every entry with its pin and its trust
// state, one line each.
func PluginList() ([]string, error) {
	dir := paths.DataDir()
	entries, err := loadPlugins(filepath.Join(dir, "plugins.yaml"))
	if err != nil {
		return nil, err
	}
	approved, err := loadTrust(filepath.Join(dir, "plugins.trust.yaml"))
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, e := range entries {
		state := "not approved"
		if rec, ok := approved[e.Name]; ok {
			digest := "unknown"
			if path, err := resolvePluginCommand(e.Command); err == nil {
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
		enabled := "enabled"
		if !e.isEnabled() {
			enabled = "disabled"
		}
		pin := "-"
		if e.SHA256 != "" {
			pin = "pinned"
		}
		lines = append(lines, fmt.Sprintf("%-16s %s %s pin=%s trust: %s", e.Name, enabled, e.Command, pin, state))
	}
	return lines, nil
}

// pluginRetry bounds how often a failing plugin spawn is retried, the anomis
// pacing.
const pluginRetry = time.Minute

// pluginStartBudget bounds the spawn and handshake of one plugin child.
const pluginStartBudget = 30 * time.Second

// ---------- the deferred catalogue ----------

// The catalogue problem, and the shape taken here: plugin tools never ride
// in the model's tools array. The array carries two stable tools instead,
// and the schemas surface as message content, which appends after the
// cached prefix instead of rewriting it: plugin_search reads a schema into
// the conversation, plugin_call drives the tool through it. The array is
// byte-stable for the life of the process, the prompt-cache prefix
// survives, and the catalogue no longer grows with every plugin installed.

const (
	pluginSearchName = "plugin_search"
	pluginCallName   = "plugin_call"
)

// PluginFaceTools returns the two stable tools that give the model reach
// into the deferred plugins. Registered only when plugins.yaml declares at
// least one entry, and never per-plugin, so the tools array does not change
// when a plugin is added, removed, approved or disabled during the
// process's life: the comps persist, the array does not move.
func PluginFaceTools() []Tool {
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if !pluginsLoaded || pluginsLoadErr != nil || len(pluginComps) == 0 {
		return nil
	}
	return []Tool{&pluginSearchTool{}, &pluginCallTool{}}
}

// pluginSearchTool is the discovery face: it reads plugin tool schemas into
// the conversation as a tool result, content the cache can keep.
type pluginSearchTool struct{}

func (t *pluginSearchTool) Name() string { return pluginSearchName }

func (t *pluginSearchTool) Description() string {
	return "Discover third-party plugin tools. Plugin tools never appear in your catalogue: search here, read the input schema from the result, then call the tool with plugin_call."
}

func (t *pluginSearchTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query":  map[string]any{"type": "string", "description": "Words to match against tool names and descriptions. Empty with plugin set lists that plugin's tools with schemas."},
			"plugin": map[string]any{"type": "string", "description": "Restrict the search to one plugin by name."},
		},
	}
}

func (t *pluginSearchTool) Translate(args map[string]any) (operation.Spec, error) {
	if args == nil {
		args = map[string]any{}
	}
	return operation.Spec{Type: pluginSearchName, Args: args}, nil
}

func (t *pluginSearchTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	query, _ := spec.Args["query"].(string)
	plugin, _ := spec.Args["plugin"].(string)
	return pluginSearchView(query, plugin), nil
}

func (t *pluginSearchTool) TranslateResult(op operation.Operation) string { return op.Output }

// pluginCallTool is the stable dispatcher: one schema slot, every deferred
// tool behind it. Its Translate resolves the named tool and returns the spec
// a direct call would have produced, so validation, bookkeeping keys and
// result rendering behave exactly as they do for a tool the model calls by
// name; execution re-resolves the registry by that name and runs there.
type pluginCallTool struct{}

func (t *pluginCallTool) Name() string { return pluginCallName }

func (t *pluginCallTool) Description() string {
	return "Call a third-party plugin tool by name. Discover what exists with plugin_search first; its results carry each tool's input schema, which args must match."
}

func (t *pluginCallTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"plugin": map[string]any{"type": "string", "description": "The plugin's name in plugins.yaml."},
			"tool":   map[string]any{"type": "string", "description": "The tool's name inside the plugin, as plugin_search showed it."},
			"args":   map[string]any{"type": "object", "description": "The tool's input arguments, matching the schema plugin_search returned."},
		},
		"required": []string{"plugin", "tool"},
	}
}

func (t *pluginCallTool) Translate(args map[string]any) (operation.Spec, error) {
	plugin, _ := args["plugin"].(string)
	toolName, _ := args["tool"].(string)
	if plugin == "" || toolName == "" {
		return operation.Spec{}, fmt.Errorf("plugin and tool are both required")
	}
	inner, _ := args["args"].(map[string]any)
	if inner == nil {
		inner = map[string]any{}
	}
	return pluginCallTranslate(plugin, toolName, inner)
}

func (t *pluginCallTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	return "", fmt.Errorf("plugin_call is a dispatcher; its calls resolve to the named tool and run there")
}

func (t *pluginCallTool) TranslateResult(op operation.Operation) string { return op.Output }

// pluginSearchView renders the discovery answer. The overview (no query, no
// plugin) lists names and counts without schemas, so a blind look costs
// almost nothing; a query or a plugin name brings the matching schemas.
func pluginSearchView(query, plugin string) string {
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if pluginsLoadErr != nil {
		return "plugins.yaml is broken: " + pluginsLoadErr.Error()
	}
	if len(pluginComps) == 0 {
		return "no plugins are configured; the operator adds them to plugins.yaml in the data dir"
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var lines []string
	matched := false
	for _, comp := range pluginComps {
		if plugin != "" && comp.entry.Name != plugin {
			continue
		}
		if !comp.entry.isEnabled() {
			if plugin != "" {
				lines = append(lines, comp.entry.Name+": disabled in plugins.yaml")
				matched = true
			}
			continue
		}
		if len(comp.tools) == 0 {
			// A plugin that is not loaded right now is context the operator
			// asked for by name or the overview is naming, never noise
			// buried under a search that missed.
			if plugin != "" || q == "" {
				lines = append(lines, fmt.Sprintf("%s: no tools available right now (%s)", comp.entry.Name, comp.note))
				matched = true
			}
			continue
		}
		if q == "" && plugin == "" {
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
			lines = append(lines, fmt.Sprintf("%s - %s\ncall as: plugin_call(plugin=%q, tool=%q)\nargs: %s", mt.Name(), mt.Description(), comp.entry.Name, mt.call(), schemaJSON))
			matched = true
		}
	}
	if !matched {
		if plugin != "" {
			return "no plugin named " + plugin + " is configured"
		}
		return "no plugin tool matches " + query
	}
	out := strings.Join(lines, "\n")
	if q == "" && plugin == "" {
		out += "\nask again with query=<words> or plugin=<name> to see a tool's input schema; the call itself goes through plugin_call."
	}
	return out
}

// pluginCallTranslate resolves the dispatcher's arguments to one deferred
// tool and returns the spec a direct call would have produced: the registry
// name, so the runner's validation, bookkeeping keys and result rendering
// treat it exactly like a tool the model called by name.
func pluginCallTranslate(plugin, toolName string, inner map[string]any) (operation.Spec, error) {
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	if pluginsLoadErr != nil {
		return operation.Spec{}, fmt.Errorf("plugins.yaml: %w", pluginsLoadErr)
	}
	var comp *pluginComp
	for _, c := range pluginComps {
		if c.entry.Name == plugin {
			comp = c
			break
		}
	}
	if comp == nil {
		return operation.Spec{}, fmt.Errorf("no plugin named %s is configured; discover what exists with plugin_search", plugin)
	}
	if !comp.entry.isEnabled() {
		return operation.Spec{}, fmt.Errorf("plugin %s is disabled in plugins.yaml", plugin)
	}
	full := plugin + "." + toolName
	for _, tl := range comp.tools {
		mt, ok := tl.(*mcpTool)
		if !ok || mt.Name() != full {
			continue
		}
		if err := ValidateArguments(mt.Schema(), inner); err != nil {
			return operation.Spec{}, fmt.Errorf("invalid arguments for %s: %v; read its schema with plugin_search first", full, err)
		}
		return operation.Spec{Type: full, Args: inner}, nil
	}
	if len(comp.tools) == 0 {
		return operation.Spec{}, fmt.Errorf("plugin %s has no tools loaded right now (%s)", plugin, comp.note)
	}
	names := make([]string, 0, len(comp.tools))
	for _, tl := range comp.tools {
		if mt, ok := tl.(*mcpTool); ok {
			names = append(names, mt.call())
		}
	}
	return operation.Spec{}, fmt.Errorf("plugin %s serves no tool named %s; its tools: %s", plugin, toolName, strings.Join(names, ", "))
}
