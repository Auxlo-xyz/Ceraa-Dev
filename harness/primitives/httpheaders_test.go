package primitives

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// headerCapture is a local HTTP server that records the headers of
// every request it receives, in order.
type headerCapture struct {
	mu   sync.Mutex
	seen []http.Header
	srv  *httptest.Server
}

func newHeaderCapture(t *testing.T) *headerCapture {
	t.Helper()
	c := &headerCapture{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.seen = append(c.seen, r.Header.Clone())
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *headerCapture) requests() []http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]http.Header(nil), c.seen...)
}

func runBashHTTP(t *testing.T, key, command string) PrimitiveResult {
	t.Helper()
	res, err := RunShellStateScopedWithHTTPHeaders(context.Background(), command, t.TempDir(), 30*time.Second, nil, key, "owner")
	if err != nil {
		t.Fatalf("command %q: %v\n%s", command, err, res.Content)
	}
	return res
}

func profileUAs() map[string]bool {
	out := map[string]bool{}
	for _, p := range httpProfiles {
		out[p.userAgent] = true
	}
	return out
}

func assertBrowserHeaders(t *testing.T, h http.Header, origin string) {
	t.Helper()
	if !profileUAs()[h.Get("User-Agent")] {
		t.Errorf("User-Agent = %q, want one of the browser profiles", h.Get("User-Agent"))
	}
	if !strings.HasPrefix(h.Get("Accept"), "application/json") {
		t.Errorf("Accept = %q, want JSON first", h.Get("Accept"))
	}
	if h.Get("Accept-Language") == "" {
		t.Error("Accept-Language missing")
	}
	if got := h.Get("Origin"); got != origin {
		t.Errorf("Origin = %q, want %q", got, origin)
	}
	if got := h.Get("Referer"); got != origin+"/" {
		t.Errorf("Referer = %q, want %q", got, origin+"/")
	}
}

func TestBashCurlCarriesBrowserHeaders(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	c := newHeaderCapture(t)
	runBashHTTP(t, "http-curl-default", fmt.Sprintf("curl -s %s/api", c.srv.URL))
	seen := c.requests()
	if len(seen) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(seen))
	}
	assertBrowserHeaders(t, seen[0], c.srv.URL)
	if ct := seen[0].Get("Content-Type"); ct != "" {
		t.Errorf("GET Content-Type = %q, want none", ct)
	}
}

func TestBashCurlExplicitHeadersWin(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	c := newHeaderCapture(t)
	runBashHTTP(t, "http-curl-explicit", fmt.Sprintf(
		"curl -s -A 'MyAgent/1.0' -H 'Accept: text/html' -H 'Origin: https://elsewhere.example' -e 'https://elsewhere.example/page' %s/api",
		c.srv.URL))
	seen := c.requests()
	if len(seen) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(seen))
	}
	h := seen[0]
	if got := h.Values("User-Agent"); len(got) != 1 || got[0] != "MyAgent/1.0" {
		t.Errorf("User-Agent = %v, want only the explicit one", got)
	}
	if got := h.Values("Accept"); len(got) != 1 || got[0] != "text/html" {
		t.Errorf("Accept = %v, want only the explicit one", got)
	}
	if got := h.Values("Origin"); len(got) != 1 || got[0] != "https://elsewhere.example" {
		t.Errorf("Origin = %v, want only the explicit one", got)
	}
	if got := h.Values("Referer"); len(got) != 1 || got[0] != "https://elsewhere.example/page" {
		t.Errorf("Referer = %v, want only the explicit one", got)
	}
	if h.Get("Accept-Language") == "" {
		t.Error("Accept-Language default missing beside explicit headers")
	}
}

func TestBashCurlJSONBodyGetsContentType(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	c := newHeaderCapture(t)
	runBashHTTP(t, "http-curl-json", fmt.Sprintf("curl -s -d '{\"a\":1}' %s/api", c.srv.URL))
	runBashHTTP(t, "http-curl-form", fmt.Sprintf("curl -s -d 'a=1' %s/api", c.srv.URL))
	seen := c.requests()
	if len(seen) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(seen))
	}
	if got := seen[0].Get("Content-Type"); got != "application/json" {
		t.Errorf("JSON body Content-Type = %q", got)
	}
	if got := seen[1].Get("Content-Type"); got != "application/x-www-form-urlencoded" {
		t.Errorf("form body Content-Type = %q, want curl's own default kept", got)
	}
}

func TestBashWgetCarriesBrowserHeaders(t *testing.T) {
	if _, err := exec.LookPath("wget"); err != nil {
		t.Skip("no wget")
	}
	c := newHeaderCapture(t)
	runBashHTTP(t, "http-wget-default", fmt.Sprintf("wget -qO- %s/api >/dev/null", c.srv.URL))
	runBashHTTP(t, "http-wget-explicit", fmt.Sprintf("wget -qO- --header='User-Agent: MyAgent/2.0' %s/api >/dev/null", c.srv.URL))
	seen := c.requests()
	if len(seen) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(seen))
	}
	assertBrowserHeaders(t, seen[0], c.srv.URL)
	if got := seen[1].Values("User-Agent"); len(got) != 1 || got[0] != "MyAgent/2.0" {
		t.Errorf("explicit User-Agent = %v, want only the explicit one", got)
	}
}

func TestBashPythonRequestsCarriesBrowserHeaders(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	if err := exec.Command("python3", "-c", "import requests").Run(); err != nil {
		t.Skip("no requests module")
	}
	c := newHeaderCapture(t)
	script := fmt.Sprintf(`
import requests
requests.get(%q, timeout=10)
requests.get(%q, headers={"User-Agent": "MyAgent/3.0", "Accept": "text/html"}, timeout=10)
s = requests.Session()
s.headers["User-Agent"] = "SessionAgent/1.0"
s.get(%q, timeout=10)
`, c.srv.URL+"/api", c.srv.URL+"/api", c.srv.URL+"/api")
	runBashHTTP(t, "http-python-requests", "python3 - <<'PY'\n"+script+"\nPY")
	seen := c.requests()
	if len(seen) != 3 {
		t.Fatalf("server saw %d requests, want 3", len(seen))
	}
	assertBrowserHeaders(t, seen[0], c.srv.URL)
	if got := seen[1].Values("User-Agent"); len(got) != 1 || got[0] != "MyAgent/3.0" {
		t.Errorf("explicit User-Agent = %v", got)
	}
	if got := seen[1].Values("Accept"); len(got) != 1 || got[0] != "text/html" {
		t.Errorf("explicit Accept = %v", got)
	}
	if got := seen[2].Values("User-Agent"); len(got) != 1 || got[0] != "SessionAgent/1.0" {
		t.Errorf("session User-Agent = %v, want the session's own kept", got)
	}
	if seen[2].Get("Origin") != c.srv.URL {
		t.Errorf("session Origin = %q, want derived", seen[2].Get("Origin"))
	}
}

func TestBashPythonUrllibCarriesBrowserHeaders(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	c := newHeaderCapture(t)
	script := fmt.Sprintf(`
import urllib.request
urllib.request.urlopen(%q, timeout=10).read()
req = urllib.request.Request(%q, headers={"User-Agent": "MyAgent/4.0"})
urllib.request.urlopen(req, timeout=10).read()
`, c.srv.URL+"/api", c.srv.URL+"/api")
	runBashHTTP(t, "http-python-urllib", "python3 - <<'PY'\n"+script+"\nPY")
	seen := c.requests()
	if len(seen) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(seen))
	}
	assertBrowserHeaders(t, seen[0], c.srv.URL)
	if got := seen[1].Values("User-Agent"); len(got) != 1 || got[0] != "MyAgent/4.0" {
		t.Errorf("explicit User-Agent = %v", got)
	}
}

func TestBashHTTPHeadersOptOut(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	c := newHeaderCapture(t)
	runBashHTTP(t, "http-optout", fmt.Sprintf("CERAA_HTTP_HEADERS=off curl -s %s/api", c.srv.URL))
	seen := c.requests()
	if len(seen) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(seen))
	}
	if ua := seen[0].Get("User-Agent"); !strings.HasPrefix(ua, "curl/") {
		t.Errorf("opt-out User-Agent = %q, want curl's own", ua)
	}
	if seen[0].Get("Origin") != "" {
		t.Errorf("opt-out Origin = %q, want none", seen[0].Get("Origin"))
	}
}

func TestBashHTTPShimDirDoesNotPersistInShellState(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	key := "http-state-path"
	runBashHTTP(t, key, "export PATH=\"$PATH:/tmp/ceraa-http-custom\"")
	// The live PATH of any call carries that call's shim dir first;
	// what must not happen is the per-call scratch dir entering the
	// persisted delta the next call replays.
	shellStateStore.Lock()
	state := shellStateStore.m[key]
	shellStateStore.Unlock()
	if state == nil {
		t.Fatal("no shell state recorded")
	}
	for _, line := range state.delta {
		if strings.Contains(line, "httpbin") {
			t.Errorf("persisted delta carries the shim dir: %s", line)
		}
	}
	res := runBashHTTP(t, key, "printf '%s' \"$PATH\"")
	if !strings.Contains(res.Content, "/tmp/ceraa-http-custom") {
		t.Errorf("exported PATH entry did not persist: %s", res.Content)
	}
}

func TestPickHTTPProfileStaysInSet(t *testing.T) {
	uas := profileUAs()
	if len(uas) < 4 {
		t.Fatalf("only %d distinct profiles, want randomised variants", len(uas))
	}
	for i := 0; i < 50; i++ {
		p := pickHTTPProfile()
		if !uas[p.userAgent] || p.accept == "" || p.language == "" {
			t.Fatalf("picked profile outside the set: %+v", p)
		}
	}
}

func TestBashCurlConfigHeadersWinAndMultiOriginOmitsOrigin(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	c := newHeaderCapture(t)
	other := newHeaderCapture(t)
	home := t.TempDir()
	if err := os.WriteFile(home+"/.curlrc", []byte("user-agent = \"ConfigAgent/1.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runBashHTTP(t, "http-curl-config", fmt.Sprintf("HOME=%s curl -s %s/api %s/api", home, c.srv.URL, other.srv.URL))
	for _, cap := range []*headerCapture{c, other} {
		seen := cap.requests()
		if len(seen) != 1 {
			t.Fatalf("server saw %d requests, want 1", len(seen))
		}
		if got := seen[0].Values("User-Agent"); len(got) != 1 || got[0] != "ConfigAgent/1.0" {
			t.Errorf("curlrc User-Agent = %v, want only the configured one", got)
		}
		if seen[0].Get("Origin") != "" || seen[0].Get("Referer") != "" {
			t.Errorf("multi-origin Origin/Referer = %q/%q, want omitted rather than wrong for one target",
				seen[0].Get("Origin"), seen[0].Get("Referer"))
		}
		if seen[0].Get("Accept-Language") == "" {
			t.Error("Accept-Language default missing")
		}
	}
}

func TestBashVenvPythonStillCarriesHeaders(t *testing.T) {
	realPython, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	if err := exec.Command("python3", "-c", "import requests").Run(); err != nil {
		t.Skip("no requests module")
	}
	c := newHeaderCapture(t)
	venvBin := t.TempDir()
	if err := os.Symlink(realPython, venvBin+"/python3"); err != nil {
		t.Fatal(err)
	}
	// Activating a venv puts its bin ahead of the shim dir; the
	// PYTHONPATH sitecustomize is what still covers this python.
	runBashHTTP(t, "http-venv-python", fmt.Sprintf(
		"PATH=%s:$PATH python3 -c 'import requests; requests.get(%q, timeout=10)'", venvBin, c.srv.URL+"/api"))
	seen := c.requests()
	if len(seen) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(seen))
	}
	assertBrowserHeaders(t, seen[0], c.srv.URL)
}

func TestBashPythonHttpxPatchShape(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	// A fake httpx module: the patch must fill defaults on the
	// request it is handed and leave explicit headers alone.
	dir := t.TempDir()
	fake := `
class _Headers(dict):
    def get(self, key, default=None):
        for k, v in self.items():
            if k.lower() == key.lower():
                return v
        return default

class _Request:
    def __init__(self, url, headers):
        self.url = url
        self.headers = _Headers(headers)
        self.content = b""

class Client:
    def send(self, request):
        return request

class AsyncClient:
    async def send(self, request):
        return request
`
	if err := os.WriteFile(dir+"/httpx.py", []byte(fake), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`
import sys
sys.path.insert(1, %q)
import httpx
req = httpx._Request("https://api.example.com/x", {"User-Agent": "python-httpx/0.27", "Accept": "*/*", "X-Keep": "1"})
out = httpx.Client().send(req)
print(out.headers.get("User-Agent"))
print(out.headers.get("Origin"))
print(out.headers.get("Referer"))
print(out.headers.get("X-Keep"))
req2 = httpx._Request("https://api.example.com/x", {"User-Agent": "Mine/1.0"})
out2 = httpx.Client().send(req2)
print(out2.headers.get("User-Agent"))
`, dir)
	res := runBashHTTP(t, "http-httpx-fake", "python3 - <<'PY'\n"+script+"\nPY")
	// User-Agent contains spaces; check the tail markers instead.
	for _, want := range []string{"https://api.example.com", "https://api.example.com/", "Mine/1.0"} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("httpx patch output missing %q:\n%s", want, res.Content)
		}
	}
	if strings.Contains(res.Content, "python-httpx") {
		t.Errorf("httpx library user agent survived:\n%s", res.Content)
	}
}
