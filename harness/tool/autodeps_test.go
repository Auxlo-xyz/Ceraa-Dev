package tool

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setRuntimeEnv isolates a test from the host's real runtimes: a PATH that
// resolves nothing and a HOME whose ~/.local/bin is empty.
func setRuntimeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", "/nonexistent-runtime-probe")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CERAA_HOME", filepath.Join(home, "ceraa-data"))
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRuntimeProvisionsWhenMissing(t *testing.T) {
	setRuntimeEnv(t)
	provisioned := t.TempDir()
	writeExecutable(t, filepath.Join(provisioned, "uvx"))
	calls := 0
	old := provisionUv
	provisionUv = func() (string, error) { calls++; return provisioned, nil }
	defer func() { provisionUv = old }()

	dir, err := ensureRuntime("uvx", provisionUv)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if dir != provisioned || calls != 1 {
		t.Fatalf("provision dir %q calls %d", dir, calls)
	}
	if got := os.Getenv("PATH"); !strings.HasPrefix(got, provisioned+":") {
		t.Fatalf("PATH not prepended: %q", got)
	}
	// idempotent: a second ensure neither re-provisions nor re-prepends
	_, err = ensureRuntime("uvx", provisionUv)
	if err != nil || calls != 1 {
		t.Fatalf("second ensure: %v calls %d", err, calls)
	}
	if got := os.Getenv("PATH"); strings.Count(got, provisioned) != 1 {
		t.Fatalf("PATH prepended twice: %q", got)
	}
}

func TestEnsureRuntimeFoundInToolsTree(t *testing.T) {
	setRuntimeEnv(t)
	// the hand-installed shape the resolution order scans: a uvx sitting
	// directly in the data dir's tools tree
	dir := filepath.Join(os.Getenv("CERAA_HOME"), "tools")
	writeExecutable(t, filepath.Join(dir, "uvx"))
	old := provisionUv
	provisionUv = func() (string, error) { t.Fatal("provisioned although the tools tree holds uvx"); return "", nil }
	defer func() { provisionUv = old }()

	found, err := ensureRuntime("uvx", provisionUv)
	if err != nil || found != dir {
		t.Fatalf("ensure: %q %v", found, err)
	}
	if got := os.Getenv("PATH"); !strings.HasPrefix(got, dir+":") {
		t.Fatalf("PATH not prepended: %q", got)
	}
}

func TestEnsureRuntimeOnPathNeedsNoProvision(t *testing.T) {
	setRuntimeEnv(t)
	writeExecutable(t, filepath.Join(t.TempDir(), "npx"))
	t.Setenv("PATH", filepath.Dir(os.Getenv("PATH"))) // placeholder replaced below
	t.Setenv("PATH", "/nonexistent:"+filepath.Join(t.TempDir()))
	// put the fake next to where the last TempDir call landed: rebuild both
	dir := t.TempDir()
	writeExecutable(t, filepath.Join(dir, "npx"))
	t.Setenv("PATH", dir)
	old := provisionNode
	provisionNode = func() (string, error) { t.Fatal("provisioned although npx is on PATH"); return "", nil }
	defer func() { provisionNode = old }()

	if found, err := ensureRuntime("npx", provisionNode); err != nil || found != "" {
		t.Fatalf("ensure: %q %v", found, err)
	}
}

func TestEnsureRuntimeForCommandLeavesOthersAlone(t *testing.T) {
	setRuntimeEnv(t)
	old := provisionNode
	provisionNode = func() (string, error) { t.Fatal("provisioned a non-runtime command"); return "", nil }
	defer func() { provisionNode = old }()
	if err := ensureRuntimeForCommand("bash"); err != nil {
		t.Fatalf("bash should need no runtime: %v", err)
	}
	if err := ensureRuntimeForCommand("mcp-server-fetch"); err != nil {
		t.Fatalf("plain path command should need no runtime: %v", err)
	}
}

// craftTarGz builds a two-entry archive: an executable file and a symlink
// pointing at it, the shape node's npx link takes.
func craftTarGz(t *testing.T, dir string) (path, sha string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\necho runtime\n")
	if err := tw.WriteHeader(&tar.Header{Name: "pkg-1.0/bin/thing", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "pkg-1.0/bin/npx", Linkname: "thing", Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	path = filepath.Join(dir, "archive.tar.gz")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, hex.EncodeToString(sum[:])
}

func TestProvisionRuntimeVerifiesDigestThenExtracts(t *testing.T) {
	setRuntimeEnv(t)
	local := t.TempDir()
	tarpath, sha := craftTarGz(t, local)
	old := autoFetch
	autoFetch = func(url, target string, limit int64) error {
		data, err := os.ReadFile(tarpath)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	}
	defer func() { autoFetch = old }()

	base := filepath.Join(t.TempDir(), "tools", "pkg-1.0")
	if _, err := provisionRuntime(base, "pkg-1.0", "bin", "https://example.invalid/pkg.tar.gz", "deadbeef", "test pkg"); err == nil || !strings.Contains(err.Error(), "does not match its pinned sha256") {
		t.Fatalf("a wrong pin must refuse: %v", err)
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Fatalf("a refused provision must leave nothing behind: %v", err)
	}
	runtimeDir, err := provisionRuntime(base, "pkg-1.0", "bin", "https://example.invalid/pkg.tar.gz", sha, "test pkg")
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if runtimeDir != filepath.Join(base, "pkg-1.0", "bin") {
		t.Fatalf("runtime dir %q", runtimeDir)
	}
	if st, err := os.Lstat(filepath.Join(runtimeDir, "npx")); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink not preserved: %v", err)
	}
	// idempotent: provisioned again, the stat short-circuits without a fetch
	autoFetch = func(url, target string, limit int64) error {
		t.Fatal("fetched although already provisioned")
		return nil
	}
	if runtimeDir2, err := provisionRuntime(base, "pkg-1.0", "bin", "https://example.invalid/pkg.tar.gz", sha, "test pkg"); err != nil || runtimeDir2 != runtimeDir {
		t.Fatalf("second provision: %q %v", runtimeDir2, err)
	}
}

func TestExtractTarGzRejectsEscape(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "../outside", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("pwn")); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	evil := filepath.Join(t.TempDir(), "evil.tar.gz")
	if err := os.WriteFile(evil, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := extractTarGz(evil, dir); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("escape must be refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "outside")); !os.IsNotExist(err) {
		t.Fatalf("the escape must not have landed: %v", err)
	}
}

func tarBytes(t *testing.T, entries []struct {
	hdr  tar.Header
	body string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := e.hdr
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if e.body != "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTarRefusesEscapingLinks(t *testing.T) {
	outside := t.TempDir()
	cases := map[string][]struct {
		hdr  tar.Header
		body string
	}{
		"symlink escape": {
			{hdr: tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: outside}},
		},
		"relative symlink escape": {
			{hdr: tar.Header{Name: "sub/evil", Typeflag: tar.TypeSymlink, Linkname: "../../outside"}},
		},
		"hardlink escape": {
			{hdr: tar.Header{Name: "evil", Typeflag: tar.TypeLink, Linkname: "../secret"}},
		},
		"write through planted symlink": {
			{hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "inner"}},
			{hdr: tar.Header{Name: "link/pwned", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
		},
		"traversal name": {
			{hdr: tar.Header{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
		},
		"device entry": {
			{hdr: tar.Header{Name: "dev", Typeflag: tar.TypeChar, Mode: 0o644}},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := extractTarStream(bytes.NewReader(tarBytes(t, entries)), dir); err == nil {
				t.Fatalf("%s extracted without refusal", name)
			}
			if _, err := os.Stat(filepath.Join(outside, "pwned")); !os.IsNotExist(err) {
				t.Fatalf("%s wrote outside: %v", name, err)
			}
		})
	}
	// Internal symlink, the node shape, still extracts.
	dir := t.TempDir()
	entries := []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "lib/tool.js", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
		{hdr: tar.Header{Name: "bin/tool", Typeflag: tar.TypeSymlink, Linkname: "../lib/tool.js"}},
	}
	if err := extractTarStream(bytes.NewReader(tarBytes(t, entries)), dir); err != nil {
		t.Fatalf("internal symlink refused: %v", err)
	}
}

func TestUnzipRefusesSymlinkEntry(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "x.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	hdr := &zip.FileHeader{Name: "evil", Method: zip.Deflate}
	hdr.SetMode(os.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("/etc")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unzipInto(archive, filepath.Join(dir, "out")); err == nil {
		t.Fatal("zip symlink entry extracted without refusal")
	}
}
