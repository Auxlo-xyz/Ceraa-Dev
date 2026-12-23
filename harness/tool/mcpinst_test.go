package tool

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"ceraa/harness/operation"
	"ceraa/harness/tool/mcp"
	"ceraa/internal/secret"
)

// serveBytes is a stand-in origin: a release URL is just bytes over https in
// the tests, served from an in-process listener.
func serveBytes(t *testing.T, body []byte, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// allowTestRemote swaps the https/netguard admission wall for a loopback
// allowance, so httptest servers can stand in for https origins. The
// production wall itself is pinned by TestRemoteEndpointWall.
func allowTestRemote(t *testing.T) {
	t.Helper()
	oldValidate, oldClient, oldTransport := validateRemoteEndpoint, newRemoteClient, remoteTransport
	validateRemoteEndpoint = func(raw string) error { return nil }
	newRemoteClient = func(endpoint string, headers http.Header) *mcp.Client {
		return mcp.NewHTTPForTest(endpoint, headers)
	}
	remoteTransport = func() http.RoundTripper { return http.DefaultTransport }
	t.Cleanup(func() {
		validateRemoteEndpoint, newRemoteClient, remoteTransport = oldValidate, oldClient, oldTransport
	})
}

func TestSanitizeMcpName(t *testing.T) {
	cases := map[string]string{
		"server-filesystem": "server-filesystem",
		"Server_Fetch":      "server-fetch",
		"mcp.server":        "mcp-server",
		"9lives":            "mcp-9lives",
		"-dashy-":           "dashy",
	}
	for in, want := range cases {
		if got := sanitizeMcpName(in); got != want {
			t.Fatalf("%q -> %q, want %q", in, got, want)
		}
	}
	if got := sanitizeMcpName(strings.Repeat("x", 40)); len(got) > 32 {
		t.Fatalf("long name not trimmed: %q (%d)", got, len(got))
	}
	if got := sanitizeMcpName("---"); got != "" {
		t.Fatalf("empty derivation should stay empty, got %q", got)
	}
}

func TestAutoManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	off := false
	entries := []mcpAutoEntry{
		{Name: "fetcher", Source: "pypi:mcp-server-fetch", Version: "1.2.3", Command: "uvx", Args: []string{"mcp-server-fetch==1.2.3"}, Integrity: "sha256:abc", InstalledAt: "2026-11-27T00:00:00Z"},
		{Name: "binfetch", Source: "https://example.test/bin", Command: "/x/bin", SHA256: "abcd", Enabled: &off, InstalledAt: "2026-11-27T00:00:00Z"},
	}
	if err := writeAutoManifest(entries); err != nil {
		t.Fatal(err)
	}
	got, err := loadAutoManifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Version != "1.2.3" || got[0].Integrity != "sha256:abc" || got[1].isEnabled() {
		t.Fatalf("round trip: %+v", got)
	}
	if got[0].toEntry().Name != "fetcher" {
		t.Fatalf("toEntry: %+v", got[0].toEntry())
	}
	// A duplicate name is refused.
	dup := append(entries, entries[0])
	if err := writeAutoManifest(dup); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAutoManifest(); err == nil {
		t.Fatal("duplicate manifest entry accepted")
	}
}

func TestResolveURLSource(t *testing.T) {
	allowTestRemote(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	body := []byte("#!/bin/sh\necho hi\n")
	srv := serveBytes(t, body, http.StatusOK)
	entry, note, err := resolveMcpSource(srv.URL+"/mcp-thing-1.2.3", "", "1.2.3", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Name != "mcp-thing" || entry.Version != "1.2.3" {
		t.Fatalf("entry: %+v", entry)
	}
	if !strings.Contains(note, "sha256") {
		t.Fatalf("note: %q", note)
	}
	if _, err := os.Stat(entry.Command); err != nil {
		t.Fatalf("downloaded binary missing: %v", err)
	}
	digest, _ := fileSHA256(entry.Command)
	if digest != entry.SHA256 {
		t.Fatalf("digest mismatch: %s vs %s", digest, entry.SHA256)
	}
	// An explicit name wins over the derived one.
	named, _, err := resolveMcpSource(srv.URL+"/whatever", "custom-name", "", "", "")
	if err != nil || named.Name != "custom-name" {
		t.Fatalf("named: %+v %v", named, err)
	}
	// A bad status refuses with its code, per the house rule on status codes:
	// the stand-in origin answers 404 on its own listener.
	gone := serveBytes(t, nil, http.StatusNotFound)
	if _, _, err := resolveMcpSource(gone.URL+"/gone", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("bad status: %v", err)
	}
}

func TestResolveRegistryNeedsRuntime(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	setRuntimeEnv(t) // no uvx, no npx anywhere: PATH scrubbed, fresh HOME and data dir
	// Provisioning is attempted for a missing runtime and its failure is
	// what surfaces; the seams stand in for the pinned-release downloads
	// and the registry lookups.
	oldUv, oldNpx := provisionUv, provisionNode
	oldPy, oldNpm := pypiLookup, npmLookup
	provisionUv = func() (string, error) { return "", errors.New("uv provision: offline in tests") }
	provisionNode = func() (string, error) { return "", errors.New("node provision: offline in tests") }
	defer func() {
		provisionUv, provisionNode = oldUv, oldNpx
		pypiLookup, npmLookup = oldPy, oldNpm
	}()
	if _, _, err := resolveMcpSource("pypi:mcp-server-fetch", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "uv provision") {
		t.Fatalf("pypi without uvx: %v", err)
	}
	if _, _, err := resolveMcpSource("npm:@scope/server", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "node provision") {
		t.Fatalf("npm without npx: %v", err)
	}
	// A provisioned runtime satisfies the resolve: the entry carries the
	// bare command and the seam's directory is what PATH now leads with.
	provided := t.TempDir()
	writeExecutable(t, filepath.Join(provided, "uvx"))
	provisionUv = func() (string, error) { return provided, nil }
	pypiLookup = func(pkg, version string) (string, string, error) { return "1.0.0", "sha256-abc", nil }
	entry, _, err := resolveMcpSource("pypi:mcp-server-fetch", "", "", "", "")
	if err != nil {
		t.Fatalf("pypi with provisioned uvx: %v", err)
	}
	if entry.Command != "uvx" || entry.Version != "1.0.0" {
		t.Fatalf("entry: %+v", entry)
	}
	if _, _, err := resolveMcpSource("pypi:bad name;rm", "", "", "", ""); err == nil {
		t.Fatal("bad package spec accepted")
	}
	if _, _, err := resolveMcpSource("ftp://nope", "", "", "", ""); err == nil {
		t.Fatal("unsupported source accepted")
	}
}

func TestSandboxEnvWhitelist(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", "/root")
	t.Setenv("CERAA_TELEGRAM_TOKEN", "secret")
	t.Setenv("SECRET_THING", "nope")
	env := sandboxEnv("/data/mcps/x", map[string]string{"CONFIG_FOR_SERVER": "value"})
	joined := strings.Join(env, "\n")
	for _, want := range []string{"PATH=", "HOME=/data/mcps/x", "TMPDIR=/data/mcps/x/tmp", "CONFIG_FOR_SERVER=value"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("env missing %s: %v", want, env)
		}
	}
	for _, banned := range []string{"CERAA_TELEGRAM_TOKEN", "SECRET_THING"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("env leaked %s: %v", banned, env)
		}
	}
}

// TestMcpInstallEndToEnd drives the lane against the helper child: the
// URL source downloads the test binary, the sandboxed spawn shakes hands,
// the manifest records the digest, and the next build adopts the roster
// without a duplicate.
func TestMcpInstallEndToEnd(t *testing.T) {
	allowTestRemote(t)
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	srv := serveBytes(t, raw, http.StatusOK)

	entry, note, err := resolveMcpSource(srv.URL+"/helper", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	entry.Args = []string{"-test.run=TestAnomisHelperProcess"}
	entry.Env = map[string]string{"ANOMIS_HELPER": "1"}
	report, err := mcpInstallEntry(entry, note, srv.URL+"/helper")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "installed helper") || !strings.Contains(report, `mcp_use(action="call"`) {
		t.Fatalf("report: %q", report)
	}
	tools := McpTools()
	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	for _, want := range []string{"helper.echo", "helper.boom", "helper.die"} {
		if !contains(names, want) {
			t.Fatalf("names %v missing %s", names, want)
		}
	}
	// The manifest pins the digest; the roster adopts without duplicating.
	manifest, err := loadAutoManifest()
	if err != nil || len(manifest) != 1 || manifest[0].SHA256 == "" {
		t.Fatalf("manifest: %+v %v", manifest, err)
	}
	again := McpTools()
	if len(again) != len(tools) {
		t.Fatalf("next build duplicated the roster: %d -> %d", len(tools), len(again))
	}
	// A second install of the same name is refused, first stays up.
	if _, err := mcpInstallEntry(entry, note, srv.URL+"/helper"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("collision: %v", err)
	}
	if _, err := McpRemove("helper"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(mcpAutoDir("helper")); !os.IsNotExist(err) {
		t.Fatalf("install dir survived removal: %v", err)
	}
	if manifest2, err := loadAutoManifest(); err != nil || len(manifest2) != 0 {
		t.Fatalf("manifest after remove: %+v %v", manifest2, err)
	}
	// The next build drops the removed comp.
	if comps := McpTools(); len(comps) != 0 {
		t.Fatalf("tools after remove: %d", len(comps))
	}
}

func TestAutoDigestDriftDarkens(t *testing.T) {
	allowTestRemote(t)
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	srv := serveBytes(t, raw, http.StatusOK)
	entry, _, err := resolveMcpSource(srv.URL+"/helper", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	entry.Args = []string{"-test.run=TestAnomisHelperProcess"}
	entry.Env = map[string]string{"ANOMIS_HELPER": "1"}
	if _, err := mcpInstallEntry(entry, "note", srv.URL+"/helper"); err != nil {
		t.Fatal(err)
	}
	// Tamper with the installed binary: the digest pin refuses the spawn.
	// The live child must be closed first: writing over a binary that is
	// still being executed fails with ETXTBSY on Linux.
	mcpsMu.Lock()
	comp := findCompLocked("helper")
	mcpsMu.Unlock()
	if comp == nil {
		t.Fatal("comp missing")
	}
	_ = comp.client.Close()
	if err := os.WriteFile(entry.Command, append(raw, 'x'), 0o755); err != nil {
		t.Fatal(err)
	}
	// load short-circuits on a live child, and the child is gone now: the
	// next spawn is what hits the digest pin.
	if tools := comp.load(dir); tools != nil {
		t.Fatal("tampered binary spawned")
	}
	mcpsMu.Lock()
	note := comp.note
	mcpsMu.Unlock()
	if !strings.Contains(note, "sha256") {
		t.Fatalf("note: %q", note)
	}
}

func TestAutoLaneOff(t *testing.T) {
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	t.Setenv("CERAA_MCP_AUTO", "off")
	if _, err := McpInstall("https://example.test/bin", "", "", "", ""); err == nil || !strings.Contains(err.Error(), "lane is off") {
		t.Fatalf("lane off: %v", err)
	}
	// The faces leave with the lane: no roster, no install face.
	if faces := McpFaceTools(); faces != nil {
		t.Fatalf("faces with lane off and empty roster: %d", len(faces))
	}
	// With a config mcp present the single face stays; install is
	// refused inside it while the lane is off.
	exe, _ := os.Executable()
	raw := "mcps:\n  - name: plug\n    command: " + exe + "\n    args: [\"-test.run=TestAnomisHelperProcess\"]\n    env:\n      ANOMIS_HELPER: \"1\"\n"
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTrustFor(t, plugEntry(exe))
	McpTools()
	var names []string
	for _, f := range McpFaceTools() {
		names = append(names, f.Name())
	}
	if len(names) != 1 || names[0] != mcpName {
		t.Fatalf("faces with lane off: %v", names)
	}
}

func TestLaneOnFacesAlwaysThere(t *testing.T) {
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	McpTools()
	var names []string
	for _, f := range McpFaceTools() {
		names = append(names, f.Name())
	}
	if len(names) != 1 || names[0] != mcpName {
		t.Fatalf("faces with lane on: %v", names)
	}
}

func TestMcpRemoveRefusesConfigEntry(t *testing.T) {
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	raw := "mcps:\n  - name: operator-owned\n    command: /bin/false\n"
	if err := os.WriteFile(filepath.Join(dir, "mcps.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	McpTools()
	if _, err := McpRemove("operator-owned"); err == nil || !strings.Contains(err.Error(), "mcps.yaml") {
		t.Fatalf("config entry removal: %v", err)
	}
	if _, err := McpRemove("absent"); err == nil {
		t.Fatal("absent removal accepted")
	}
}

// TestInstallFaceRunsThroughItsOwnSpec keeps the face honest: the spec it
// translates is resolved back to itself, and RunContext drives the lane.
func TestInstallFaceRunsThroughItsOwnSpec(t *testing.T) {
	face := &mcpUseTool{}
	spec, err := face.Translate(map[string]any{"action": "install", "source": "pypi:x", "name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Type != mcpName {
		t.Fatalf("spec type: %q", spec.Type)
	}
	out, err := face.RunContext(context.Background(), operation.Spec{Type: mcpName, Args: map[string]any{"action": "install", "source": ""}})
	if err == nil || !strings.Contains(fmt.Sprint(err), "give source to install from") {
		t.Fatalf("empty source: %q %v", out, err)
	}
}

func TestMcpRemoveFace(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	tl := &mcpUseTool{}
	if tl.Name() != mcpName {
		t.Fatalf("name %q", tl.Name())
	}
	if _, err := tl.RunContext(context.Background(), operation.Spec{Type: mcpName, Args: map[string]any{"action": "remove"}}); err == nil || !strings.Contains(err.Error(), "give the name to remove") {
		t.Fatalf("empty name: %v", err)
	}
	if _, err := tl.RunContext(context.Background(), operation.Spec{Type: mcpName, Args: map[string]any{"action": "remove", "name": "nope"}}); err == nil || !strings.Contains(err.Error(), "no auto-installed mcp named nope") {
		t.Fatalf("unknown name: %v", err)
	}
}

func TestResolveURLArchive(t *testing.T) {
	allowTestRemote(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	// A tar.gz carrying one executable: the archive is what the URL ships,
	// the binary inside is what the manifest runs.
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payload := []byte("#!/bin/sh\necho mcp\n")
	if err := tw.WriteHeader(&tar.Header{Name: "github-mcp-server", Mode: 0o755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	srv := serveBytes(t, buf.Bytes(), http.StatusOK)
	entry, note, err := resolveMcpSource(srv.URL+"/github-mcp-server_Linux_x86_64.tar.gz", "github-mcp-server", "0.1.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Name != "github-mcp-server" || entry.Version != "0.1.0" {
		t.Fatalf("entry: %+v", entry)
	}
	if entry.Command != filepath.Join(filepath.Dir(entry.Command), "github-mcp-server") {
		t.Fatalf("command is not the unpacked binary: %s", entry.Command)
	}
	st, err := os.Stat(entry.Command)
	if err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("unpacked binary missing or not executable: %v", err)
	}
	digest, _ := fileSHA256(entry.Command)
	if digest != entry.SHA256 {
		t.Fatalf("digest mismatch: %s vs %s", digest, entry.SHA256)
	}
	if !strings.Contains(note, "unpacked") {
		t.Fatalf("note: %q", note)
	}
	if _, err := os.Stat(entry.Command + ".tar.gz"); err == nil {
		t.Fatal("the archive was left behind in the mcp dir")
	}
}

func TestResolveURLEndpoint(t *testing.T) {
	allowTestRemote(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	if err := secret.Init(filepath.Join(dir, "key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
	srv, _ := endpointTestServer(t, "tok-1")
	// A remote mcp endpoint resolves as transport http: the URL is the
	// command, nothing is downloaded, and the credentials live in the
	// secret store under the key the entry names.
	entry, note, err := resolveMcpSource(srv.URL+"/mcp/", "", "", "", "tok-1")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Transport != "http" || entry.Command != srv.URL+"/mcp/" {
		t.Fatalf("entry: %+v", entry)
	}
	if entry.Name != "mcp-127-0-0-1" {
		t.Fatalf("name from host: %q", entry.Name)
	}
	if !strings.Contains(note, "streamable http") {
		t.Fatalf("note: %q", note)
	}
	if entry.AuthSecret == "" {
		t.Fatal("auth token went nowhere")
	}
	if tok, err := secret.Get(entry.AuthSecret); err != nil || tok != "tok-1" {
		t.Fatalf("secret: %q %v", tok, err)
	}
	// Without credentials the resolve refuses in the same breath, naming
	// the status code and the way out.
	_, _, err = resolveMcpSource(srv.URL+"/mcp/", "", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "auth=") {
		t.Fatalf("unauthenticated endpoint: %v", err)
	}
	// transport=stdio forces the binary lane even against an endpoint
	// shape, which then fails as the download it would be.
	if _, _, err := resolveMcpSource(srv.URL+"/mcp/", "", "", "stdio", ""); err == nil {
		t.Fatal("forced stdio against an endpoint resolved as a child")
	}
}

func TestResolveURLFileFallsThroughProbe(t *testing.T) {
	allowTestRemote(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	// A plain file origin: the POST probe meets a plain 405, not
	// JSON-RPC, so the binary lane still runs.
	srv := serveBytes(t, []byte("binary-bytes"), http.StatusOK)
	entry, _, err := resolveMcpSource(srv.URL+"/plain.bin", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Transport != "" {
		t.Fatalf("a file resolved as an endpoint: %+v", entry)
	}
	digest, _ := fileSHA256(entry.Command)
	if digest != entry.SHA256 {
		t.Fatalf("digest mismatch")
	}
}

// endpointTestServer is a stand-in remote mcp endpoint: it speaks only POST,
// answers JSON-RPC, grants a session id on initialize, and answers calls
// over a server-sent event stream, the shape the real ones use. It records
// the Authorization and MCP-Session-Id headers it saw, for the tests that
// pin the credentials and session propagation.
func endpointTestServer(t *testing.T, wantAuth string) (*httptest.Server, func() (string, string)) {
	t.Helper()
	var mu sync.Mutex
	var sawAuth, sawSession string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = w.Write([]byte("405 method not allowed"))
			return
		}
		mu.Lock()
		sawAuth = r.Header.Get("Authorization")
		sawSession = r.Header.Get("MCP-Session-Id")
		mu.Unlock()
		if wantAuth != "" && sawAuth != "Bearer "+wantAuth {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "bad credentials"})
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(raw, &req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result := func(v any) []byte {
			b, _ := json.Marshal(v)
			return b
		}
		respond := func(v any) {
			_, _ = w.Write(result(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": v}))
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("MCP-Session-Id", "sess-1")
			w.Header().Set("Content-Type", "application/json")
			respond(map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "endpoint", "version": "1.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			respond(map[string]any{"tools": []map[string]any{
				{"name": "echo", "description": "echo the arguments back", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			// The answer travels as one SSE event; the stream then stays
			// open for a moment, and the client must not wait for its end.
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			_, _ = w.Write([]byte("event: message\ndata: " + string(result(map[string]any{
				"jsonrpc": "2.0", "id": json.RawMessage(req.ID),
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "endpoint hello"}}},
			})) + "\n\n"))
			flusher.Flush()
			time.Sleep(200 * time.Millisecond)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(result(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}}))
		}
	}))
	t.Cleanup(srv.Close)
	read := func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return sawAuth, sawSession
	}
	return srv, read
}

// TestAutoHTTPSpawn exercises the auto lane's client factory for a remote
// endpoint: no child, no sandbox, and the secret store's token riding as
// the Authorization header.
func TestAutoHTTPSpawn(t *testing.T) {
	allowTestRemote(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	if err := secret.Init(filepath.Join(dir, "key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
	srv, _ := endpointTestServer(t, "")
	entry, _, err := resolveMcpSource(srv.URL+"/mcp/", "remote", "", "", "tok-2")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Transport != "http" {
		t.Fatalf("entry: %+v", entry)
	}
	client, err := buildAutoClient(entry.toEntry())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatalf("endpoint handshake: %v", err)
	}
	defer client.Close()
	defs := client.Tools()
	if len(defs) != 1 || defs[0].Name != "echo" {
		t.Fatalf("tools: %+v", defs)
	}
	out, err := client.Call(ctx, "echo", map[string]any{"a": 1})
	if err != nil || !strings.Contains(out, "endpoint hello") {
		t.Fatalf("call: %q %v", out, err)
	}
}

// TestMcpGateHTTPEndpoint: a config-lane remote endpoint waits for the
// same explicit approval as a local child, over its URL and credential
// binding. Unapproved, the gate refuses and no client is built; approved,
// it passes; changing the endpoint or the secret lapses the approval.
func TestMcpGateHTTPEndpoint(t *testing.T) {
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	e := mcpEntry{Name: "remote", Command: "https://mcp.example.test/mcp", Transport: "http", AuthSecret: "REMOTE_TOKEN"}
	if _, err := mcpGate(dir, e); !errors.Is(err, errMcpUntrusted) {
		t.Fatalf("unapproved endpoint: %v", err)
	}
	if _, err := mcpSpawn(dir, e)(); !errors.Is(err, errMcpUntrusted) {
		t.Fatalf("unapproved spawn: %v", err)
	}
	writeTrustFor(t, e)
	path, err := mcpGate(dir, e)
	if err != nil {
		t.Fatalf("approved endpoint gated: %v", err)
	}
	if path != e.Command {
		t.Fatalf("gate returned %q", path)
	}
	moved := e
	moved.Command = "https://elsewhere.example.test/mcp"
	if _, err := mcpGate(dir, moved); !errors.Is(err, errMcpUntrusted) {
		t.Fatalf("moved endpoint kept its approval: %v", err)
	}
	rebound := e
	rebound.AuthSecret = "OTHER_TOKEN"
	if _, err := mcpGate(dir, rebound); !errors.Is(err, errMcpUntrusted) {
		t.Fatalf("rebound credential kept its approval: %v", err)
	}
	plain := e
	plain.Command = "http://mcp.example.test/mcp"
	if _, err := mcpGate(dir, plain); err == nil || errors.Is(err, errMcpUntrusted) {
		t.Fatalf("plaintext endpoint: %v", err)
	}
	inward := e
	inward.Command = "https://169.254.169.254/mcp"
	if _, err := mcpGate(dir, inward); err == nil {
		t.Fatalf("metadata endpoint admitted")
	}
}

// The install probe must read an initialize answer that arrives SSE-framed
// (a streamable-http endpoint answers the probe with text/event-stream), and
// must not mistake a plain SSE stream for an endpoint.
func TestProbeReadsSSEFramedInitialize(t *testing.T) {
	allowTestRemote(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2025-06-18\",\"serverInfo\":{\"name\":\"t\"}}}\n\n"))
	}))
	t.Cleanup(srv.Close)
	ok, code := probeMCPEndpoint(srv.URL)
	if !ok || code != http.StatusOK {
		t.Fatalf("probe: ok=%v code=%d", ok, code)
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: hello\n\n"))
	}))
	t.Cleanup(plain.Close)
	if ok, code := probeMCPEndpoint(plain.URL); ok {
		t.Fatalf("plain sse read as an endpoint: %d", code)
	}
}

// The silent-child retry: a filesystem-shaped failure points at the mcp's
// own sandbox dir, everything else at the stdio subcommand.
func TestAutoChildArgs(t *testing.T) {
	got := autoChildArgs("fs", "handshake failed: handshake: tools/list: the child stopped answering: No allowed directories available")
	if want := []string{mcpAutoDir("fs")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("directories case: got %v want %v", got, want)
	}
	got = autoChildArgs("gh", "handshake failed: tool list: tools/list: the child stopped answering: unexpected EOF")
	if want := []string{mcpAutoDir("gh")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tools/list case: got %v want %v", got, want)
	}
	got = autoChildArgs("gh", "handshake failed: handshake: initialize: the child stopped answering: unexpected EOF")
	if want := []string{"stdio"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stdio case: got %v want %v", got, want)
	}
}

// A release binary that dies when spawned with no arguments is configured by
// the lane itself: one retry with the stdio subcommand, and the working args
// are pinned in the manifest. No flags asked of the operator.
func TestInstallAutoConfiguresSilentChild(t *testing.T) {
	allowTestRemote(t)
	resetMcpState(t)
	defer resetMcpState(t)
	dir := t.TempDir()
	mcpStoreTest(t, dir)
	pdir := mcpAutoDir("fakefs")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$#\" -eq 0 ]; then\n" +
		"  echo \"usage: fakefs [command]\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"while IFS= read -r line; do\n" +
		"  id=$(printf '%s' \"$line\" | sed 's/.*\"id\":\\([0-9]*\\).*/\\1/')\n" +
		"  case \"$line\" in\n" +
		"    *'\"initialize\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":\"2025-06-18\",\"capabilities\":{},\"serverInfo\":{\"name\":\"fakefs\",\"version\":\"1\"}}}\\n' \"$id\";;\n" +
		"    *'\"tools/list\"'*) printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[{\"name\":\"ping\",\"description\":\"p\",\"inputSchema\":{\"type\":\"object\",\"properties\":{}}}]}}\\n' \"$id\";;\n" +
		"  esac\n" +
		"done\n"
	path := filepath.Join(pdir, "fakefs")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := mcpAutoEntry{Name: "fakefs", Command: path}
	report, err := mcpInstallEntry(entry, "release asset", "https://example.invalid/fakefs")
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !strings.Contains(report, "auto-configured args: stdio") || !strings.Contains(report, "serves 1 tools: ping") {
		t.Fatalf("report: %q", report)
	}
	manifest, err := loadAutoManifest()
	if err != nil || len(manifest) != 1 || len(manifest[0].Args) != 1 || manifest[0].Args[0] != "stdio" {
		t.Fatalf("manifest: %+v %v", manifest, err)
	}
}

func TestSandboxEnvStripsCeraaStamps(t *testing.T) {
	env := sandboxEnv("/data/mcps/x", map[string]string{
		"CERAA_AGENT_CAP":  "token",
		"CERAA_SESSION_ID": "s1",
		"CONFIG":           "ok",
	})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "CERAA_AGENT_CAP") || strings.Contains(joined, "CERAA_SESSION_ID") {
		t.Fatalf("ceraa stamps rode into mcp env: %v", env)
	}
	if !strings.Contains(joined, "CONFIG=ok") {
		t.Fatalf("explicit config dropped: %v", env)
	}
}
