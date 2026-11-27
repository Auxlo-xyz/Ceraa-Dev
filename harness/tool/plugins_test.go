package tool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
)

// resetPluginState clears the package-level loader state between tests:
// comps persist across registry builds by design, tests start clean.
func resetPluginState(t *testing.T) {
	t.Helper()
	pluginsMu.Lock()
	defer pluginsMu.Unlock()
	pluginComps = nil
	pluginsLoaded = false
	pluginsLoadErr = nil
	pluginsDataDir = ""
}

func writePluginFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPluginConfigParses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plugins.yaml")
	raw := `
plugins:
  - name: echo-plugin
    command: /usr/local/bin/echo-plugin
    args: ["serve", "--verbose"]
    version: "1.2"
    sha256: ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef0123456789
    env:
      TOKEN: from-config
  - name: silent
    command: silent
    enabled: false
  - name: plain
    command: plain
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := loadPlugins(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries: %d", len(entries))
	}
	first := entries[0]
	if first.Command != "/usr/local/bin/echo-plugin" || len(first.Args) != 2 || first.Version != "1.2" {
		t.Fatalf("fields: %+v", first)
	}
	if first.Env["TOKEN"] != "from-config" || !first.isEnabled() {
		t.Fatalf("env or enabled: %+v", first)
	}
	if !strings.EqualFold(first.SHA256, first.SHA256) || first.SHA256 == "" {
		t.Fatalf("pin: %q", first.SHA256)
	}
	if entries[1].isEnabled() {
		t.Fatalf("disabled entry read as enabled")
	}
	if !entries[2].isEnabled() {
		t.Fatalf("default should be enabled")
	}
}

func TestPluginConfigRefuses(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"bad name": `
plugins:
  - name: "9bad"
    command: x
`,
		"no command": `
plugins:
  - name: ok
`,
		"duplicate": `
plugins:
  - name: ok
    command: x
  - name: ok
    command: y
`,
	}
	for label, raw := range cases {
		path := filepath.Join(dir, "plugins.yaml")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadPlugins(path); err == nil {
			t.Fatalf("%s: expected a refusal", label)
		}
	}
	// A missing file is an empty roster, not an error.
	entries, err := loadPlugins(filepath.Join(dir, "absent.yaml"))
	if err != nil || entries != nil {
		t.Fatalf("missing config: %v, %v", entries, err)
	}
}

func TestPluginGateTrust(t *testing.T) {
	dir := t.TempDir()
	bin := writePluginFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	entry := pluginEntry{Name: "echoer", Command: bin}

	// No approval on file: the gate refuses with the pending marker.
	if _, err := pluginGate(dir, entry); !errors.Is(err, errPluginUntrusted) {
		t.Fatalf("unapproved: %v", err)
	}

	// Approve over the current binary: the gate passes and names the child.
	digest, err := fileSHA256(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTrust(filepath.Join(dir, "plugins.trust.yaml"), map[string]pluginTrustEntry{
		"echoer": {SHA256: digest, ApprovedAt: "2026-11-27T00:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	path, err := pluginGate(dir, entry)
	if err != nil || path != bin {
		t.Fatalf("approved gate: %q, %v", path, err)
	}

	// The binary changes: the approval lapses.
	writePluginFile(t, dir, "child.sh", "#!/bin/sh\nexit 1\n")
	if _, err := pluginGate(dir, entry); !errors.Is(err, errPluginUntrusted) {
		t.Fatalf("changed binary: %v", err)
	}
}

func TestPluginGatePin(t *testing.T) {
	dir := t.TempDir()
	bin := writePluginFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	entry := pluginEntry{Name: "echoer", Command: bin, SHA256: "0000000000000000000000000000000000000000000000000000000000000000"}
	if _, err := pluginGate(dir, entry); err == nil || errors.Is(err, errPluginUntrusted) {
		t.Fatalf("pin mismatch: %v", err)
	}
}

func TestPluginApproveRecords(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	bin := writePluginFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	raw := "plugins:\n  - name: echoer\n    command: " + bin + "\n"
	if err := os.WriteFile(filepath.Join(dir, "plugins.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := PluginApprove("echoer")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	want, _ := fileSHA256(bin)
	if digest != want {
		t.Fatalf("digest: %s, want %s", digest, want)
	}
	approved, err := loadTrust(filepath.Join(dir, "plugins.trust.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := approved["echoer"]; !ok || rec.SHA256 != want || rec.ApprovedAt == "" {
		t.Fatalf("record: %+v", rec)
	}
	// An unknown name refuses without writing anything.
	if _, err := PluginApprove("absent"); err == nil {
		t.Fatalf("unknown name approved")
	}
}

func TestPluginListRenders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	bin := writePluginFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	raw := "plugins:\n  - name: echoer\n    command: " + bin + "\n  - name: quiet\n    command: " + bin + "\n    enabled: false\n"
	if err := os.WriteFile(filepath.Join(dir, "plugins.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := PluginList()
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines: %v", lines)
	}
	fields := strings.Fields(lines[0])
	if fields[0] != "echoer" || fields[1] != "enabled" || !strings.Contains(lines[0], "not approved") {
		t.Fatalf("first: %q", lines[0])
	}
	fields = strings.Fields(lines[1])
	if fields[0] != "quiet" || fields[1] != "disabled" {
		t.Fatalf("second: %q", lines[1])
	}
}

// TestPluginToolsEndToEnd drives the whole loop against the same helper
// server the anomis adapter tests use: config file, trust gate, spawn,
// namespaced registration, and a real call through the namespaced tool.
func TestPluginToolsEndToEnd(t *testing.T) {
	resetPluginState(t)
	defer resetPluginState(t)
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw := `
plugins:
  - name: plug
    command: ` + exe + `
    args: ["-test.run=TestAnomisHelperProcess"]
    env:
      CERAA_ANOMIS_HELPER: "1"
  - name: gate
    command: ` + exe + `
    args: ["-test.run=TestAnomisHelperProcess"]
    env:
      CERAA_ANOMIS_HELPER: "1"
`
	if err := os.WriteFile(filepath.Join(dir, "plugins.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// First build: only the approved plugin loads; the gate holds the other.
	digest, _ := fileSHA256(exe)
	if err := writeTrust(filepath.Join(dir, "plugins.trust.yaml"), map[string]pluginTrustEntry{
		"plug": {SHA256: digest, ApprovedAt: "2026-11-27T00:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	tools := PluginTools()
	if len(tools) != 3 {
		t.Fatalf("approved plugin tools: %d", len(tools))
	}
	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	for _, want := range []string{"plug.echo", "plug.boom", "plug.die"} {
		if !contains(names, want) {
			t.Fatalf("names %v missing %s", names, want)
		}
	}

	// The namespaced tool resolves back to itself and calls the child under
	// its own name.
	mt, ok := tools[0].(*mcpTool)
	if !ok {
		t.Fatalf("tools[0] is %T", tools[0])
	}
	spec, err := mt.Translate(map[string]any{"hello": "world"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.Type != mt.Name() {
		t.Fatalf("spec type %q is not the registry name %q", spec.Type, mt.Name())
	}
	out, err := mt.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("run output: %q", out)
	}

	// Approving the held plugin picks it up on the next build, no restart:
	// the gate is re-read, never backed off.
	if _, err := PluginApprove("gate"); err != nil {
		t.Fatalf("approve gate: %v", err)
	}
	again := PluginTools()
	if len(again) != 6 {
		t.Fatalf("after approval: %d tools", len(again))
	}
	var gateNames []string
	for _, tl := range again {
		gateNames = append(gateNames, tl.Name())
	}
	if !contains(gateNames, "gate.echo") {
		t.Fatalf("namespaced gate tools missing: %v", gateNames)
	}
}

func TestPluginReportLines(t *testing.T) {
	resetPluginState(t)
	defer resetPluginState(t)
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw := `
plugins:
  - name: plug
    command: ` + exe + `
    args: ["-test.run=TestAnomisHelperProcess"]
    env:
      CERAA_ANOMIS_HELPER: "1"
  - name: held
    command: /bin/false
`
	if err := os.WriteFile(filepath.Join(dir, "plugins.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, _ := fileSHA256(exe)
	if err := writeTrust(filepath.Join(dir, "plugins.trust.yaml"), map[string]pluginTrustEntry{
		"plug": {SHA256: digest, ApprovedAt: "2026-11-27T00:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	ReportPlugins(&b)
	text := b.String()
	if !strings.Contains(text, "plugin plug ready (3 tools") {
		t.Fatalf("ready line: %q", text)
	}
	if !strings.Contains(text, "plugin held NOT available") || !strings.Contains(text, "not approved yet") {
		t.Fatalf("pending line: %q", text)
	}
}

// TestNamespacedMCPToolUsesChildName checks the adapter split directly: the
// registry sees name.tool, the child sees its own name, and a recorded
// operation resolves by the registry name.
func TestNamespacedMCPToolUsesChildName(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := mcp.New(exe, "-test.run=TestAnomisHelperProcess")
	c.Env = append(os.Environ(), "CERAA_ANOMIS_HELPER=1")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("helper start: %v", err)
	}
	defer c.Close()

	tool := &mcpTool{name: "plug.echo", callName: "echo", description: "d", schema: map[string]any{"type": "object"}, client: c}
	spec, err := tool.Translate(map[string]any{"x": "1"})
	if err != nil || spec.Type != "plug.echo" {
		t.Fatalf("translate: %v, %v", spec.Type, err)
	}
	if got, err := tool.RunContext(context.Background(), spec); err != nil || got == "" {
		t.Fatalf("run through the child name: %q, %v", got, err)
	}
	// The runner resolves the operation back to this adapter by registry name.
	if got := tool.TranslateResult(operation.Operation{Output: "ok"}); got != "ok" {
		t.Fatalf("translate result: %q", got)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
