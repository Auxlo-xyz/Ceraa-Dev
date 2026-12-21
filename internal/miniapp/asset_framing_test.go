package miniapp

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"ceraa/internal/backup"
)

// The page crosses the tunnel framed and gzipped. Unframed, Go streams it
// chunked and a tunnel reset mid-stream is ERR_INCOMPLETE_CHUNKED_ENCODING
// in the WebView: no page at all. Raw, it is three times the bytes.
func TestShellIsFramedAndGzipped(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	got := httptest.NewRecorder()
	server.Handler().ServeHTTP(got, req)
	if got.Code != http.StatusOK {
		t.Fatalf("/ = %d, want 200", got.Code)
	}
	if enc := got.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", enc)
	}
	cl, err := strconv.Atoi(got.Header().Get("Content-Length"))
	if err != nil || cl != got.Body.Len() {
		t.Errorf("Content-Length = %q, body %d bytes", got.Header().Get("Content-Length"), got.Body.Len())
	}
	raw, _, _ := embeddedAsset("index.html")
	if got.Body.Len() >= len(raw)/2 {
		t.Errorf("gzipped shell %d bytes, raw %d: compression not applied", got.Body.Len(), len(raw))
	}
	zr, err := gzip.NewReader(bytes.NewReader(got.Body.Bytes()))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil || !bytes.Equal(plain, raw) {
		t.Errorf("gunzipped shell differs from embedded page (err %v)", err)
	}
}

func TestShellWithoutGzipIsStillFramed(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	got := do(t, server.Handler(), http.MethodGet, "/", "")
	if got.Code != http.StatusOK {
		t.Fatalf("/ = %d, want 200", got.Code)
	}
	if enc := got.Header().Get("Content-Encoding"); enc != "" {
		t.Errorf("Content-Encoding = %q without an offer", enc)
	}
	cl, err := strconv.Atoi(got.Header().Get("Content-Length"))
	if err != nil || cl != got.Body.Len() {
		t.Errorf("Content-Length = %q, body %d bytes", got.Header().Get("Content-Length"), got.Body.Len())
	}
}

func TestJSONIsFramed(t *testing.T) {
	got := httptest.NewRecorder()
	writeJSON(got, map[string]any{"blob": string(make([]byte, 8192))})
	cl, err := strconv.Atoi(got.Header().Get("Content-Length"))
	if err != nil || cl != got.Body.Len() {
		t.Errorf("Content-Length = %q, body %d bytes", got.Header().Get("Content-Length"), got.Body.Len())
	}
}

// Baseline pin (2026-12-21, Emperor confirmed noticeably faster open):
// the served shell is the pre-gzipped bytes shipped in the binary, byte
// for byte, never recompressed or decompressed on the way out, and the
// transfer stays under the load-weight cap. Raising the cap is a
// deliberate decision in the commit that explains the weight.
func TestShellServesPreGzippedBytesUnderCap(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Accept-Encoding", "gzip")
	got := httptest.NewRecorder()
	server.Handler().ServeHTTP(got, req)
	if got.Code != http.StatusOK {
		t.Fatalf("/ = %d, want 200", got.Code)
	}
	pre, ok := embeddedAssetGz("index.html")
	if !ok {
		t.Fatal("no pre-gzipped shell embedded")
	}
	if !bytes.Equal(got.Body.Bytes(), pre) {
		t.Errorf("served shell %d bytes differs from pre-gzipped embedded %d bytes", got.Body.Len(), len(pre))
	}
	if got.Body.Len() > 155_000 {
		t.Errorf("shell transfer regressed: %d bytes, baseline cap is 155000 (measured 140882 on 2026-12-21)", got.Body.Len())
	}
	if vary := got.Header().Get("Vary"); vary != "Accept-Encoding" {
		t.Errorf("Vary = %q, want Accept-Encoding", vary)
	}
}

// Every asset crosses framed, gzip offered or not. Only assets with a
// pre-compressed copy may answer gzip; fonts are already compressed and
// must go raw but still framed.
func TestEveryAssetIsFramed(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	names := append([]string{"index.html", "mascot.svg"}, fontAssets...)
	for _, name := range names {
		for _, offer := range []string{"gzip", ""} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/"+name, nil)
			if offer != "" {
				req.Header.Set("Accept-Encoding", offer)
			}
			server.serveAsset(rec, req, name)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s offer %q = %d, want 200", name, offer, rec.Code)
			}
			cl, err := strconv.Atoi(rec.Header().Get("Content-Length"))
			if err != nil || cl != rec.Body.Len() {
				t.Errorf("%s offer %q: Content-Length = %q, body %d bytes", name, offer, rec.Header().Get("Content-Length"), rec.Body.Len())
			}
			_, precompressed := embeddedAssetGz(name)
			wantEnc := ""
			if offer == "gzip" && precompressed {
				wantEnc = "gzip"
			}
			if enc := rec.Header().Get("Content-Encoding"); enc != wantEnc {
				t.Errorf("%s offer %q: Content-Encoding = %q, want %q", name, offer, enc, wantEnc)
			}
		}
	}
}

// A client refusing gzip (gzip;q=0) gets the raw page, still framed.
func TestGzipRefusalServesRawFramed(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Accept-Encoding", "gzip;q=0")
	got := httptest.NewRecorder()
	server.Handler().ServeHTTP(got, req)
	if enc := got.Header().Get("Content-Encoding"); enc != "" {
		t.Errorf("Content-Encoding = %q despite gzip;q=0", enc)
	}
	cl, err := strconv.Atoi(got.Header().Get("Content-Length"))
	if err != nil || cl != got.Body.Len() {
		t.Errorf("Content-Length = %q, body %d bytes", got.Header().Get("Content-Length"), got.Body.Len())
	}
}

// Downloads frame too: session export and backup download carry an exact
// Content-Length so a tunnel reset cannot pass off a truncated bundle as
// complete.
func TestDownloadsAreFramed(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	initData := initDataFor(t, testToken, testUser, 0)

	exported := do(t, server.Handler(), http.MethodGet, "/api/sessions/ses-fixture/export", initData)
	if exported.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", exported.Code, exported.Body.String())
	}
	cl, err := strconv.Atoi(exported.Header().Get("Content-Length"))
	if err != nil || cl != exported.Body.Len() || cl == 0 {
		t.Errorf("export Content-Length = %q, body %d bytes", exported.Header().Get("Content-Length"), exported.Body.Len())
	}

	if err := os.MkdirAll(backup.BackupDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	name := "pin" + backup.Extension
	payload := bytes.Repeat([]byte("ceraa"), 4096)
	if err := os.WriteFile(filepath.Join(backup.BackupDir(), name), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	download := do(t, server.Handler(), http.MethodGet, "/api/backup/"+name, initData)
	if download.Code != http.StatusOK {
		t.Fatalf("backup download = %d: %s", download.Code, download.Body.String())
	}
	cl, err = strconv.Atoi(download.Header().Get("Content-Length"))
	if err != nil || cl != len(payload) || download.Body.Len() != len(payload) {
		t.Errorf("backup Content-Length = %q, body %d bytes, want %d", download.Header().Get("Content-Length"), download.Body.Len(), len(payload))
	}
}
