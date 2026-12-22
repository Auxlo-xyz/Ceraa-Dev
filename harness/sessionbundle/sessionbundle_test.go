package sessionbundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/sessionstore"
)

// fakeStore is an in-memory session store over a real directory, so the
// bundle tests exercise the same sidecar and record paths as production
// without needing the faze database.
type fakeStore struct {
	t        *testing.T
	dir      string
	sessions map[string]*sessionstore.Session
}

func newFakeStore(t *testing.T) *fakeStore {
	t.Helper()
	return &fakeStore{t: t, dir: t.TempDir(), sessions: map[string]*sessionstore.Session{}}
}

func (f *fakeStore) Exists(id string) bool { _, ok := f.sessions[id]; return ok }

func (f *fakeStore) Load(id string) (*sessionstore.Session, error) {
	sess, ok := f.sessions[id]
	if !ok {
		return &sessionstore.Session{ID: id}, nil
	}
	return cloneSession(f.t, sess), nil
}

func (f *fakeStore) Save(sess *sessionstore.Session) error {
	f.sessions[sess.ID] = cloneSession(f.t, sess)
	return nil
}

func (f *fakeStore) Dir() string { return f.dir }

func cloneSession(t *testing.T, sess *sessionstore.Session) *sessionstore.Session {
	t.Helper()
	raw, err := json.Marshal(sess)
	if err != nil {
		t.Fatal(err)
	}
	var out sessionstore.Session
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

const zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestExportImportRoundTrip(t *testing.T) {
	sourceRoot := t.TempDir()
	filesRoot := t.TempDir()
	workspace := filepath.Join(sourceRoot, "workspace")
	edited := writeTestFile(t, filepath.Join(workspace, "src", "main.go"), "package main\n")
	shot := writeTestFile(t, filepath.Join(filesRoot, "file_1.png"), "not really a png")
	outside := writeTestFile(t, filepath.Join(t.TempDir(), "secret.txt"), "must not travel")

	store := newFakeStore(t)
	store.sessions["sess-1"] = &sessionstore.Session{
		ID:             "sess-1",
		Title:          "Round trip",
		RecordedReads:  []string{edited, outside},
		RecordedWrites: []string{edited},
		Messages: []sessionstore.Message{
			{ToolImages: []string{shot}},
		},
		Operations: []sessionstore.Operation{
			{Args: map[string]any{"path": edited, "content": "not a path"}},
		},
	}
	sidecar := filepath.Join(store.dir, "sess-1.goal.json")
	if err := os.WriteFile(sidecar, []byte(`{"objective":"ship it","status":"active","todos":[{"content":"pack the bundle","status":"pending","priority":"high"}],"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var bundle bytes.Buffer
	manifest, err := Export(store, "sess-1", &bundle, Options{
		WithFiles: true,
		Roots:     []Root{{Name: "workspace", Path: workspace}, {Name: "files", Path: filesRoot}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 2 {
		t.Fatalf("manifest files = %+v, want the edited file and the image only", manifest.Files)
	}
	for _, entry := range manifest.Files {
		if !entry.Included {
			t.Fatalf("entry %+v was not included", entry)
		}
	}
	if len(manifest.Sidecars) != 1 || manifest.Sidecars[0] != "sess-1.goal.json" {
		t.Fatalf("sidecars = %v", manifest.Sidecars)
	}

	// A different install: different root paths, same names.
	targetWorkspace := t.TempDir()
	targetFiles := t.TempDir()
	target := newFakeStore(t)
	result, err := Import(target, bytes.NewReader(bundle.Bytes()), ImportOptions{
		Roots: []Root{{Name: "workspace", Path: targetWorkspace}, {Name: "files", Path: targetFiles}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0] != "sess-1" {
		t.Fatalf("sessions = %v", result.Sessions)
	}
	if len(result.FilesRestored) != 2 {
		t.Fatalf("files restored = %v", result.FilesRestored)
	}
	restored := target.sessions["sess-1"]
	if restored == nil {
		t.Fatal("session was not restored")
	}
	if len(restored.RecordedReads) != 2 || restored.RecordedReads[0] != edited {
		t.Fatalf("recorded reads changed: %v", restored.RecordedReads)
	}
	got, err := os.ReadFile(filepath.Join(targetWorkspace, "src", "main.go"))
	if err != nil || string(got) != "package main\n" {
		t.Fatalf("workspace file not restored: %q %v", got, err)
	}
	if _, err := os.ReadFile(filepath.Join(targetFiles, "file_1.png")); err != nil {
		t.Fatalf("files dir file not restored: %v", err)
	}
	// The goal restores through the goal store, where Load reads it, not
	// as a plain sidecar file nothing loads.
	targetGoals, err := goal.New(target.dir)
	if err != nil {
		t.Fatal(err)
	}
	restoredGoal, exists, err := targetGoals.Load(goal.SessionKey("sess-1"))
	if err != nil || !exists || restoredGoal.Objective != "ship it" || len(restoredGoal.Todos) != 1 {
		t.Fatalf("goal not restored: %+v exists=%t err=%v", restoredGoal, exists, err)
	}
}

func TestExportWithoutFilesListsReferencesOnly(t *testing.T) {
	workspace := t.TempDir()
	touched := writeTestFile(t, filepath.Join(workspace, "a.txt"), "a")
	store := newFakeStore(t)
	store.sessions["s"] = &sessionstore.Session{ID: "s", RecordedReads: []string{touched}}

	var bundle bytes.Buffer
	manifest, err := Export(store, "s", &bundle, Options{Roots: []Root{{Name: "workspace", Path: workspace}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Included {
		t.Fatalf("files = %+v, want one reference with no content", manifest.Files)
	}
	names := bundleEntries(t, bundle.Bytes())
	for name := range names {
		if len(name) > 6 && name[:6] == "files/" {
			t.Fatalf("bundle carries file content %q despite WithFiles=false", name)
		}
	}
}

func TestImportRefusesExistingSessionUnlessForced(t *testing.T) {
	workspace := t.TempDir()
	store := newFakeStore(t)
	store.sessions["s"] = &sessionstore.Session{ID: "s", Title: "first"}
	var bundle bytes.Buffer
	if _, err := Export(store, "s", &bundle, Options{Roots: []Root{{Name: "workspace", Path: workspace}}}); err != nil {
		t.Fatal(err)
	}

	_, err := Import(store, bytes.NewReader(bundle.Bytes()), ImportOptions{Roots: []Root{{Name: "workspace", Path: workspace}}})
	var exists *ExistsError
	if !errors.As(err, &exists) || len(exists.IDs) != 1 || exists.IDs[0] != "s" {
		t.Fatalf("err = %v, want ExistsError for s", err)
	}
	if store.sessions["s"].Title != "first" {
		t.Fatal("a refused import still changed the session")
	}

	if _, err := Import(store, bytes.NewReader(bundle.Bytes()), ImportOptions{
		Roots: []Root{{Name: "workspace", Path: workspace}},
		Force: true,
	}); err != nil {
		t.Fatalf("forced import: %v", err)
	}
}

func TestImportRejectsEscapingFileEntry(t *testing.T) {
	workspace := t.TempDir()
	bundle := craftBundle(t, Manifest{
		Format:   Format,
		Version:  Version,
		Sessions: []SessionEntry{{ID: "s"}},
		Files: []FileEntry{{
			Root: "workspace", Rel: "../escape.txt", Size: 1, SHA256: zeroHash, Included: true,
		}},
	}, map[string][]byte{
		"sessions/s.json":   []byte(`{"id":"s"}`),
		"files/" + zeroHash: []byte("x"),
	})
	store := newFakeStore(t)
	_, err := Import(store, bytes.NewReader(bundle), ImportOptions{Roots: []Root{{Name: "workspace", Path: workspace}}})
	if err == nil {
		t.Fatal("an escaping file entry was accepted")
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(workspace), "escape.txt")); statErr == nil {
		t.Fatal("the escaping entry was written")
	}
	if len(store.sessions) != 0 {
		t.Fatal("a rejected bundle still wrote a session")
	}
}

func TestImportRejectsUnknownEntryName(t *testing.T) {
	bundle := craftBundle(t, Manifest{
		Format:   Format,
		Version:  Version,
		Sessions: []SessionEntry{{ID: "s"}},
	}, map[string][]byte{
		"sessions/s.json": []byte(`{"id":"s"}`),
		"../evil":         []byte("x"),
	})
	_, err := Import(newFakeStore(t), bytes.NewReader(bundle), ImportOptions{})
	if err == nil {
		t.Fatal("a parent-directory entry was accepted")
	}
}

func TestImportSkipsFilesForUnknownRoot(t *testing.T) {
	const xHash = "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"
	bundle := craftBundle(t, Manifest{
		Format:   Format,
		Version:  Version,
		Sessions: []SessionEntry{{ID: "s"}},
		Files: []FileEntry{{
			Root: "elsewhere", Rel: "a.txt", Size: 1, SHA256: xHash, Included: true,
		}},
	}, map[string][]byte{
		"sessions/s.json": []byte(`{"id":"s"}`),
		"files/" + xHash:  []byte("x"),
	})
	result, err := Import(newFakeStore(t), bytes.NewReader(bundle), ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.FilesSkipped) != 1 || len(result.FilesRestored) != 0 {
		t.Fatalf("result = %+v, want the file skipped", result)
	}
}

func TestImportRejectsUnsupportedVersion(t *testing.T) {
	bundle := craftBundle(t, Manifest{
		Format:   Format,
		Version:  Version + 1,
		Sessions: []SessionEntry{{ID: "s"}},
	}, map[string][]byte{"sessions/s.json": []byte(`{"id":"s"}`)})
	if _, err := Import(newFakeStore(t), bytes.NewReader(bundle), ImportOptions{}); err == nil {
		t.Fatal("a future bundle version was accepted")
	}
}

func bundleEntries(t *testing.T, raw []byte) map[string]bool {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err != nil {
			return names
		}
		names[hdr.Name] = true
	}
}

// craftBundle builds a bundle by hand, for the cases Export never produces.
func craftBundle(t *testing.T, manifest Manifest, extra map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	index, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	write("manifest.json", index)
	for name, data := range extra {
		write(name, data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInspectReportsCollisionAndWritesNothing(t *testing.T) {
	source := newFakeStore(t)
	root := t.TempDir()
	touched := writeTestFile(t, filepath.Join(root, "main.go"), "package main\n")
	source.sessions["alpha"] = &sessionstore.Session{ID: "alpha", RecordedReads: []string{touched}}
	var buf bytes.Buffer
	if _, err := Export(source, "alpha", &buf, Options{WithFiles: true, Roots: []Root{{Name: "workspace", Path: root}}}); err != nil {
		t.Fatal(err)
	}
	inspection, err := Inspect(source, bytes.NewReader(buf.Bytes()), ImportOptions{Roots: []Root{{Name: "workspace", Path: root}}})
	if err != nil {
		t.Fatal(err)
	}
	if !inspection.NeedsForce || len(inspection.Existing) != 1 || inspection.Existing[0] != "alpha" {
		t.Fatalf("inspection = %+v", inspection)
	}
	if len(inspection.FilesSkip) != 1 || len(inspection.FilesRestore) != 0 {
		t.Fatalf("existing file should skip without force: %+v", inspection)
	}
}

func TestRedactJSONKeepsDocumentParseable(t *testing.T) {
	raw := []byte(`{"usage":{"input_tokens":12345678,"total_tokens":99999999},"note":"api_key=abcdefgh12345678"}`)
	out := redactJSON(raw)
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("redacted export no longer parses: %v (%s)", err, out)
	}
	usage := doc["usage"].(map[string]any)
	if usage["input_tokens"] != float64(12345678) || usage["total_tokens"] != float64(99999999) {
		t.Fatalf("usage numbers corrupted: %v", usage)
	}
	if note := doc["note"].(string); note == "api_key=abcdefgh12345678" {
		t.Fatalf("credential in string value survived: %s", note)
	}
}
