package tool

import (
	"ceraa/internal/sessiondb"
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

// resetMcpState clears the package-level loader state between tests:
// comps persist across registry builds by design, tests start clean.
func resetMcpState(t *testing.T) {
	t.Helper()
	mcpsMu.Lock()
	defer mcpsMu.Unlock()
	mcpComps = nil
	mcpsLoaded = false
	mcpsLoadErr = nil
	mcpsAutoErr = nil
	mcpsDataDir = ""
}

func writeMcpFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeTrustFor records a full-configuration approval for entry, the way
// McpApprove would, so gate tests start from an approved state.
func writeTrustFor(t *testing.T, entry mcpEntry) {
	t.Helper()
	resolved, binaryDigest := "", ""
	if entry.Transport != "http" {
		path, err := resolveMcpCommand(entry.Command)
		if err != nil {
			t.Fatal(err)
		}
		resolved = path
		binaryDigest, err = fileSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	configDigest, err := mcpApprovalDigest(entry, resolved, binaryDigest)
	if err != nil {
		t.Fatal(err)
	}
	approved, _ := loadTrust()
	if approved == nil {
		approved = map[string]mcpTrustEntry{}
	}
	approved[entry.Name] = mcpTrustEntry{
		SHA256: binaryDigest, ConfigSHA256: configDigest,
		ApprovedAt: "2026-11-27T00:00:00Z",
	}
	if err := writeTrust(approved); err != nil {
		t.Fatal(err)
	}
}

// plugEntry is the helper-child config entry several tests declare.
func plugEntry(exe string) mcpEntry {
	return mcpEntry{
		Name: "plug", Command: exe,
		Args: []string{"-test.run=TestAnomisHelperProcess"},
		Env:  map[string]string{"ANOMIS_HELPER": "1"},
	}
}

func TestMcpConfigParses(t *testing.T) {
	raw := `
mcps:
  - name: echo-mcp
    command: /usr/local/bin/echo-mcp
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
	entries, err := parseMcps([]byte(raw))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries: %d", len(entries))
	}
	first := entries[0]
	if first.Command != "/usr/local/bin/echo-mcp" || len(first.Args) != 2 || first.Version != "1.2" {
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

func TestMcpConfigRefuses(t *testing.T) {
	cases := map[string]string{
		"bad name": `
mcps:
  - name: "9bad"
    command: x
`,
		"no command": `
mcps:
  - name: ok
`,
		"duplicate": `
mcps:
  - name: ok
    command: x
  - name: ok
    command: y
`,
	}
	for label, raw := range cases {
		if _, err := parseMcps([]byte(raw)); err == nil {
			t.Fatalf("%s: expected a refusal", label)
		}
	}
	// A missing document is an empty roster, not an error: no store doc, no
	// legacy file.
	absent := t.TempDir()
	t.Setenv("CERAA_HOME", absent)
	t.Cleanup(func() { _ = sessiondb.Close() })
	entries, err := loadMcps()
	if err != nil || entries != nil {
		t.Fatalf("missing config: %v, %v", entries, err)
	}
}

func TestMcpGateTrust(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	bin := writeMcpFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	entry := mcpEntry{Name: "echoer", Command: bin}

	// No approval on file: the gate refuses with the pending marker.
	if _, err := mcpGate(dir, entry); !errors.Is(err, errMcpUntrusted) {
		t.Fatalf("unapproved: %v", err)
	}

	// Approve over the current binary: the gate passes and names the child.
	writeTrustFor(t, entry)
	path, err := mcpGate(dir, entry)
	if err != nil || path != bin {
		t.Fatalf("approved gate: %q, %v", path, err)
	}

	// The binary changes: the approval lapses.
	writeMcpFile(t, dir, "child.sh", "#!/bin/sh\nexit 1\n")
	if _, err := mcpGate(dir, entry); !errors.Is(err, errMcpUntrusted) {
		t.Fatalf("changed binary: %v", err)
	}
}

func TestMcpGatePin(t *testing.T) {
	dir := t.TempDir()
	bin := writeMcpFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	entry := mcpEntry{Name: "echoer", Command: bin, SHA256: "0000000000000000000000000000000000000000000000000000000000000000"}
	if _, err := mcpGate(dir, entry); err == nil || errors.Is(err, errMcpUntrusted) {
		t.Fatalf("pin mismatch: %v", err)
	}
}

func TestMcpApproveRecords(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	bin := writeMcpFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	raw := "mcps:\n  - name: echoer\n    command: " + bin + "\n"
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := McpApprove("echoer")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	want, _ := fileSHA256(bin)
	if digest == want {
		t.Fatalf("digest is the binary digest alone; approval must cover the full configuration")
	}
	approved, err := loadTrust()
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := approved["echoer"]; !ok || rec.SHA256 != want || rec.ConfigSHA256 != digest || rec.ApprovedAt == "" {
		t.Fatalf("record: %+v", rec)
	}
	// An unknown name refuses without writing anything.
	if _, err := McpApprove("absent"); err == nil {
		t.Fatalf("unknown name approved")
	}
}

func TestMcpListRenders(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	bin := writeMcpFile(t, dir, "child.sh", "#!/bin/sh\nexit 0\n")
	raw := "mcps:\n  - name: echoer\n    command: " + bin + "\n  - name: quiet\n    command: " + bin + "\n    enabled: false\n"
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := McpList()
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

// TestMcpToolsEndToEnd drives the whole loop against the same helper
// server the anomis adapter tests use: config file, trust gate, spawn,
// namespaced registration, and a real call through the namespaced tool.
func TestMcpToolsEndToEnd(t *testing.T) {
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw := `
mcps:
  - name: plug
    command: ` + exe + `
    args: ["-test.run=TestAnomisHelperProcess"]
    env:
      ANOMIS_HELPER: "1"
  - name: gate
    command: ` + exe + `
    args: ["-test.run=TestAnomisHelperProcess"]
    env:
      ANOMIS_HELPER: "1"
`
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	// First build: only the approved mcp loads; the gate holds the other.
	writeTrustFor(t, plugEntry(exe))
	tools := McpTools()
	if len(tools) != 3 {
		t.Fatalf("approved mcp tools: %d", len(tools))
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

	// Approving the held mcp picks it up on the next build, no restart:
	// the gate is re-read, never backed off.
	if _, err := McpApprove("gate"); err != nil {
		t.Fatalf("approve gate: %v", err)
	}
	again := McpTools()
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

func TestMcpReportLines(t *testing.T) {
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw := `
mcps:
  - name: plug
    command: ` + exe + `
    args: ["-test.run=TestAnomisHelperProcess"]
    env:
      ANOMIS_HELPER: "1"
  - name: held
    command: /bin/false
`
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTrustFor(t, plugEntry(exe))
	var b strings.Builder
	ReportMcps(&b)
	text := b.String()
	if !strings.Contains(text, "mcp plug ready (3 tools") {
		t.Fatalf("ready line: %q", text)
	}
	if !strings.Contains(text, "mcp held NOT available") || !strings.Contains(text, "not approved yet") {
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
	c.Env = append(os.Environ(), "ANOMIS_HELPER=1")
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
	if got := tool.TranslateResult(operation.Operation{Output: "ok"}); !strings.Contains(got, "ceraa-untrusted") || !strings.Contains(got, "\nok\n") {
		t.Fatalf("translate result not fenced: %q", got)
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

// ---------- the deferred catalogue ----------

func TestMcpDeferredConfig(t *testing.T) {
	dir := t.TempDir()
	raw := "mcps:\n  - name: a\n    command: /bin/true\n  - name: b\n    command: /bin/true\n    deferred: false\n"
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	// The file is the legacy path here: present on disk, no stored document
	// yet, so this exercises the one-shot import.
	mcpStoreTest(t, dir)
	entries, err := loadMcps()
	if err != nil {
		t.Fatal(err)
	}
	if !entries[0].isDeferred() {
		t.Fatal("default must be deferred")
	}
	if entries[1].isDeferred() {
		t.Fatal("deferred: false must load eager")
	}
}

func TestDeferredToolsStayOutOfCatalogue(t *testing.T) {
	reg := NewRegistry()
	deferred := &mcpTool{name: "plug.echo", callName: "echo", description: "echo", deferred: true}
	eager := &mcpTool{name: "eager_probe", description: "probe"}
	registerMcpTools(reg, []Tool{deferred, eager})
	reg.Register(&mcpUseTool{})
	offered := map[string]bool{}
	for _, tl := range reg.Offered() {
		offered[tl.Name()] = true
	}
	if offered["plug.echo"] {
		t.Fatal("deferred tool leaked into the catalogue")
	}
	if !offered["eager_probe"] || !offered["mcp_use"] {
		t.Fatalf("catalogue missing tools: %v", offered)
	}
	if _, ok := reg.Get("plug.echo"); !ok {
		t.Fatal("deferred tool must still resolve for execution")
	}
}

func setMcpComps(t *testing.T, comps ...*mcpComp) {
	t.Helper()
	resetMcpState(t)
	mcpsMu.Lock()
	mcpsLoaded = true
	mcpsDataDir = t.TempDir()
	mcpComps = comps
	mcpsMu.Unlock()
}

func searchComp() *mcpComp {
	return &mcpComp{
		entry: mcpEntry{Name: "plug"},
		note:  "2 tools",
		tools: []Tool{
			&mcpTool{name: "plug.echo", callName: "echo", description: "Echo the text back.", schema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}}},
			&mcpTool{name: "plug.boom", callName: "boom", description: "Always fails.", schema: map[string]any{"type": "object"}},
		},
	}
}

func TestMcpSearchView(t *testing.T) {
	setMcpComps(t, searchComp(), &mcpComp{entry: mcpEntry{Name: "idle"}, note: "not approved yet"})
	overview := mcpSearchView("", "")
	if !strings.Contains(overview, "plug (2 tools): echo, boom") || !strings.Contains(overview, "idle has no tools available right now: not approved yet") {
		t.Fatalf("overview: %q", overview)
	}
	if strings.Contains(overview, "\"type\"") {
		t.Fatalf("overview must not carry schemas: %q", overview)
	}
	match := mcpSearchView("echo", "")
	if !strings.Contains(match, "plug.echo") || !strings.Contains(match, `mcp_use(action="call", mcp="plug", tool="echo")`) || !strings.Contains(match, "\"text\"") {
		t.Fatalf("match: %q", match)
	}
	if s := mcpSearchView("zzz", ""); !strings.Contains(s, "No MCP tool matches") {
		t.Fatalf("no match: %q", s)
	}
	if s := mcpSearchView("", "nope"); !strings.Contains(s, "no MCP tool server named nope") {
		t.Fatalf("unknown mcp: %q", s)
	}
}

func TestMcpCallTranslate(t *testing.T) {
	setMcpComps(t, searchComp(), &mcpComp{entry: mcpEntry{Name: "idle"}, note: "not approved yet"})
	spec, err := mcpCallTranslate("plug", "echo", map[string]any{"text": "hi"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.Type != "plug.echo" || spec.Args["text"] != "hi" {
		t.Fatalf("spec: %+v", spec)
	}
	if _, err := mcpCallTranslate("nope", "echo", nil); err == nil || !strings.Contains(err.Error(), "no MCP tool server named nope") {
		t.Fatalf("unknown mcp: %v", err)
	}
	if _, err := mcpCallTranslate("idle", "echo", nil); err == nil || !strings.Contains(err.Error(), "no tools ready right now") || !strings.Contains(err.Error(), "not approved yet") {
		t.Fatalf("unloaded mcp: %v", err)
	}
	if _, err := mcpCallTranslate("plug", "nope", nil); err == nil || !strings.Contains(err.Error(), "echo, boom") {
		t.Fatalf("missing tool: %v", err)
	}
	if _, err := mcpCallTranslate("plug", "echo", map[string]any{}); err == nil || !strings.Contains(err.Error(), "search first to see what it takes") {
		t.Fatalf("schema violation: %v", err)
	}
}

// TestMcpFaceEndToEnd drives the dispatcher against the helper child:
// deferred tools stay out of the catalogue, the mcp face reads the real
// schemas into the conversation, and action=call resolves to the hidden
// tool and runs it, with a schema violation refused before the child spins.
func TestMcpFaceEndToEnd(t *testing.T) {
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw := "\nmcps:\n  - name: plug\n    command: " + exe + "\n    args: [\"-test.run=TestAnomisHelperProcess\"]\n    env:\n      ANOMIS_HELPER: \"1\"\n"
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTrustFor(t, plugEntry(exe))
	reg := NewRegistry()
	registerMcpTools(reg, McpTools())
	faces := McpFaceTools()
	if len(faces) != 1 {
		t.Fatalf("faces: %d", len(faces))
	}
	for _, tl := range faces {
		reg.Register(tl)
	}
	offered := map[string]bool{}
	for _, tl := range reg.Offered() {
		offered[tl.Name()] = true
	}
	if offered["plug.echo"] || !offered["mcp_use"] {
		t.Fatalf("catalogue wrong: %v", offered)
	}
	face, ok := reg.Get("mcp_use")
	if !ok {
		t.Fatal("mcp missing")
	}
	// The helper's echo schema declares additionalProperties:false, so any
	// named argument is refused here exactly as the direct call path would
	// refuse it, and the empty call goes through.
	if _, err := face.Translate(map[string]any{"action": "call", "mcp": "plug", "tool": "echo", "args": map[string]any{"text": "x"}}); err == nil || !strings.Contains(err.Error(), "search first to see what it takes") {
		t.Fatalf("schema violation not refused: %v", err)
	}
	spec, err := face.Translate(map[string]any{"action": "call", "mcp": "plug", "tool": "echo"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if spec.Type != "plug.echo" {
		t.Fatalf("spec type: %q", spec.Type)
	}
	target, ok := reg.Get(spec.Type)
	if !ok {
		t.Fatal("target did not resolve")
	}
	runner, isRunner := target.(operation.ContextRunner)
	if !isRunner {
		t.Fatalf("target %T does not run", target)
	}
	out, err := runner.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "{}") {
		t.Fatalf("run output: %q", out)
	}
	search, _ := reg.Get("mcp_use")
	searchRunner := search.(operation.ContextRunner)
	view, err := searchRunner.RunContext(context.Background(), operation.Spec{Type: "mcp_use", Args: map[string]any{"action": "search"}})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !strings.Contains(view, "echo, boom, die") {
		t.Fatalf("search view: %q", view)
	}
}
