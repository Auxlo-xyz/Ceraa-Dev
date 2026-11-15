package tool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestDownloadedBrowserPathFindsFlatLayout pins that a chromium-named download
// directory carrying a flat chrome at its top, the layout an earlier fetcher
// left behind, is found and launched rather than pushing the host into a fresh
// download it does not need.
func TestDownloadedBrowserPathFindsFlatLayout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the flat layout candidates are unix paths")
	}
	home := t.TempDir()
	t.Setenv("CERAA_HOME", home)
	dir := filepath.Join(home, "browser", "chromium-1321438")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "chrome")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path, ok := downloadedBrowserPath()
	if !ok {
		t.Fatalf("flat chromium layout at %s was not found", binary)
	}
	if path != binary {
		t.Fatalf("got %q, want %q", path, binary)
	}
}

// TestParseCFTDownloadsAcceptsBothShapes pins that the index reader handles the
// original flat download list and the object keyed by artifact name the index
// moved to, with chrome entries leading the result either way.
func TestParseCFTDownloadsAcceptsBothShapes(t *testing.T) {
	flat := []byte(`[{"platform":"linux64","url":"https://example/chrome-linux64.zip"}]`)
	entries, err := parseCFTDownloads(flat)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Platform != "linux64" || entries[0].URL != "https://example/chrome-linux64.zip" {
		t.Fatalf("flat shape parsed wrong: %+v", entries)
	}
	object := []byte(`{"chromedriver":[{"platform":"linux64","url":"https://example/driver-linux64.zip"}],"chrome":[{"platform":"mac-arm64","url":"https://example/chrome-mac.zip"},{"platform":"linux64","url":"https://example/chrome-linux64.zip"}]}`)
	entries, err = parseCFTDownloads(object)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected every artifact entry, got %+v", entries)
	}
	if entries[0].URL != "https://example/chrome-mac.zip" {
		t.Fatalf("chrome entries should lead the result: %+v", entries)
	}
	var raw json.RawMessage = []byte(`{"nope":true}`)
	if _, err := parseCFTDownloads(raw); err == nil {
		t.Fatal("an unrecognised shape should error rather than hand back nothing")
	}
}
