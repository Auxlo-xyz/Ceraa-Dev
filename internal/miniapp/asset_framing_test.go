package miniapp

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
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
