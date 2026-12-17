package tool

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/sessionbundle"
	"ceraa/harness/sessionstore"
)

type captureSender struct {
	path    string
	caption string
	kind    MediaKind
	data    []byte
}

func (s *captureSender) SendMedia(_ context.Context, path, caption string, kind MediaKind) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s.path, s.caption, s.kind, s.data = path, caption, kind, data
	return "sent", nil
}

func bundleToolFixture(t *testing.T) (*SessionBundleTool, *captureSender, *sessionstore.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	touched := filepath.Join(workspace, "main.go")
	if err := os.WriteFile(touched, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A secret-store shaped file beside the sessions must never ride a
	// bundle: roots are workspace and files only.
	if err := os.WriteFile(filepath.Join(dir, "secrets.json"), []byte("{\"k\":\"v\"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&sessionstore.Session{
		ID:            "alpha",
		Title:         "Alpha",
		RecordedReads: []string{touched},
		Messages:      []sessionstore.Message{},
		Operations:    []sessionstore.Operation{},
	}); err != nil {
		t.Fatal(err)
	}
	sender := &captureSender{}
	tool := &SessionBundleTool{
		Store:   store,
		Roots:   []sessionbundle.Root{{Name: "workspace", Path: workspace}},
		Sender:  sender,
		TempDir: t.TempDir(),
	}
	return tool, sender, store, workspace
}

func TestSessionBundleExportCurrentDeliversBundleWithoutSecretStore(t *testing.T) {
	tool, sender, _, _ := bundleToolFixture(t)
	spec, err := tool.Translate(map[string]any{"action": "export"})
	if err != nil {
		t.Fatal(err)
	}
	// The coordinator stamps the current session id after Translate.
	spec.Args["session_id"] = "alpha"
	out, err := tool.Run(spec)
	if err != nil {
		t.Fatal(err)
	}
	if sender.kind != MediaDocument || filepath.Base(sender.path) != "alpha.session.tar.gz" {
		t.Fatalf("delivered %q kind %q", sender.path, sender.kind)
	}
	if !strings.Contains(out, "secret store is not included") || !strings.Contains(sender.caption, "keep it private") {
		t.Fatalf("missing sensitivity warning: out=%q caption=%q", out, sender.caption)
	}
	gz, err := gzip.NewReader(bytes.NewReader(sender.data))
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]bool{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = true
		if strings.Contains(hdr.Name, "secret") {
			t.Fatalf("bundle carries secret-store entry %q", hdr.Name)
		}
	}
	if !entries["manifest.json"] || !entries["sessions/alpha.json"] {
		t.Fatalf("bundle entries = %v", entries)
	}
}

func TestSessionBundleImportDryRunWritesNothingThenForceRestores(t *testing.T) {
	tool, sender, store, workspace := bundleToolFixture(t)
	spec, err := tool.Translate(map[string]any{"action": "export"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["session_id"] = "alpha"
	if _, err := tool.Run(spec); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "alpha.session.tar.gz")
	if err := os.WriteFile(bundle, sender.data, 0o644); err != nil {
		t.Fatal(err)
	}

	dry, err := tool.Translate(map[string]any{"action": "import", "path": bundle, "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Run(dry)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Dry run, nothing written") || !strings.Contains(out, "collide") {
		t.Fatalf("dry run report = %q", out)
	}
	if !store.Exists("alpha") {
		t.Fatal("dry run disturbed the existing session")
	}

	// Without force the real import refuses the collision.
	plain, err := tool.Translate(map[string]any{"action": "import", "path": bundle})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(plain); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("unforced import error = %v", err)
	}

	if err := store.Delete("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(workspace, "main.go")); err != nil {
		t.Fatal(err)
	}
	forced, err := tool.Translate(map[string]any{"action": "import", "path": bundle, "force": true})
	if err != nil {
		t.Fatal(err)
	}
	out, err = tool.Run(forced)
	if err != nil {
		t.Fatal(err)
	}
	if !store.Exists("alpha") || !strings.Contains(out, "Imported 1 session") {
		t.Fatalf("forced import out = %q exists=%v", out, store.Exists("alpha"))
	}
	if _, err := os.Stat(filepath.Join(workspace, "main.go")); err != nil {
		t.Fatalf("touched file not restored: %v", err)
	}
}

func TestSessionBundleBlockedInGroupAndPermissionGate(t *testing.T) {
	tool, _, _, _ := bundleToolFixture(t)
	tool.Blocked = "session bundles run from the owner's private chat, never a group"
	spec, err := tool.Translate(map[string]any{"action": "export"})
	if err != nil {
		t.Fatal(err)
	}
	spec.Args["session_id"] = "alpha"
	if _, err := tool.Run(spec); err == nil || !strings.Contains(err.Error(), "private chat") {
		t.Fatalf("group export error = %v", err)
	}
	if !NeedsPermission("session_bundle", map[string]any{"action": "export"}) {
		t.Fatal("export must ask")
	}
	if NeedsPermission("session_bundle", map[string]any{"action": "import", "dry_run": true}) {
		t.Fatal("dry-run import writes nothing and must not ask")
	}
	if !NeedsPermission("session_bundle", map[string]any{"action": "import", "force": true}) {
		t.Fatal("real import must ask")
	}
	if !NeedsPermission("session_bundle", map[string]any{"action": "bogus"}) {
		t.Fatal("unknown action must fail closed")
	}
}
