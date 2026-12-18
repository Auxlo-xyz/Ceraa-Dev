package sessionbundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/sessionstore"
)

func TestExportExcludesSensitiveByDefault(t *testing.T) {
	workspace := t.TempDir()
	env := writeTestFile(t, filepath.Join(workspace, ".env"), "TOKEN=supersecretvalue")
	code := writeTestFile(t, filepath.Join(workspace, "main.go"), "package main")
	store := newFakeStore(t)
	store.sessions["s"] = &sessionstore.Session{ID: "s", Scope: "owner", RecordedReads: []string{env, code}}
	var bundle bytes.Buffer
	manifest, err := Export(store, "s", &bundle, Options{WithFiles: true, Roots: []Root{{Name: "workspace", Path: workspace}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Rel != "main.go" {
		t.Fatalf("manifest files = %+v, want only main.go", manifest.Files)
	}
	if strings.Contains(bundle.String(), "supersecretvalue") {
		t.Fatal("bundle carries .env content")
	}
	// Import rederives scope: the exported owner stamp does not travel.
	target := newFakeStore(t)
	if _, err := Import(target, bytes.NewReader(bundle.Bytes()), ImportOptions{Roots: []Root{{Name: "workspace", Path: t.TempDir()}}}); err != nil {
		t.Fatal(err)
	}
	if target.sessions["s"].Scope != "" {
		t.Fatalf("imported scope = %q, want unstamped", target.sessions["s"].Scope)
	}
}

func craftBundleG6(t *testing.T, manifest Manifest, sessionJSON string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(manifest)
	write("manifest.json", string(raw))
	write("sessions/s.json", sessionJSON)
	for name, body := range files {
		write(name, body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImportRejectsHashTraversalAndMismatch(t *testing.T) {
	workspace := t.TempDir()
	base := Manifest{Format: Format, Version: Version, Session: "s", Sessions: []SessionEntry{{ID: "s"}}}
	for name, entry := range map[string]FileEntry{
		"traversal hash": {Root: "workspace", Rel: "x.txt", Size: 3, SHA256: "../../etc/passwd", Included: true},
		"hash mismatch":  {Root: "workspace", Rel: "x.txt", Size: 3, SHA256: zeroHash, Included: true},
		"size mismatch":  {Root: "workspace", Rel: "x.txt", Size: 99, SHA256: zeroHash, Included: true},
	} {
		manifest := base
		manifest.Files = []FileEntry{entry}
		bundle := craftBundleG6(t, manifest, `{"id":"s","messages":[],"operations":[]}`,
			map[string]string{"files/" + zeroHash: "abc"})
		target := newFakeStore(t)
		if _, err := Import(target, bytes.NewReader(bundle), ImportOptions{Roots: []Root{{Name: "workspace", Path: workspace}}}); err == nil {
			t.Errorf("%s: import accepted", name)
		}
		if _, err := os.Stat(filepath.Join(workspace, "x.txt")); !os.IsNotExist(err) {
			t.Errorf("%s: file was restored", name)
		}
	}
}

func TestImportCapsUnpackedSize(t *testing.T) {
	manifest := Manifest{Format: Format, Version: Version, Session: "s", Sessions: []SessionEntry{{ID: "s"}}}
	big := strings.Repeat("a", 1<<20)
	bundle := craftBundleG6(t, manifest, `{"id":"s","messages":[],"operations":[],"title":"`+big+`"}`, nil)
	target := newFakeStore(t)
	if _, err := Import(target, bytes.NewReader(bundle), ImportOptions{MaxBytes: 1024}); err == nil {
		t.Fatal("oversize unpacked bundle accepted")
	}
}
