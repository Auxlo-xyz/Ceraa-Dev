package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

func TestSessionsCommandIsRegistered(t *testing.T) {
	registerSubcommands()
	for _, command := range root.Commands() {
		if command.Name() == "sessions" {
			return
		}
	}
	t.Fatal("sessions command is not registered")
}

func TestRunSessionsListsRunsReadOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.SessionFile = dir
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := store.Save(&sessionstore.Session{
		ID:         "alpha",
		Title:      "Build report",
		Messages:   []sessionstore.Message{},
		Operations: []sessionstore.Operation{},
		Runs:       []sessionstore.Run{{ID: "run-1", Status: sessionstore.RunCompleted, Step: 3, Requests: 2, CreatedAt: created, UpdatedAt: created}},
	}); err != nil {
		t.Fatal(err)
	}
	beforeSess, err := store.Load("alpha")
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(beforeSess)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runSessions(&out, "", outputFlags{}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"Chat: alpha", "Title: Build report", "Messages: 0, replies: 1", "Last active: "} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	afterSess, err := store.Load("alpha")
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(afterSess)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("sessions inspection changed the session file")
	}
}

func TestRunSessionsKeepsEachSessionOnLabeledLines(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.SessionFile = dir
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&sessionstore.Session{
		ID:       "multiline",
		Title:    "  First line\nsecond line  ",
		Messages: []sessionstore.Message{}, Operations: []sessionstore.Operation{},
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runSessions(&out, "multiline", outputFlags{}); err != nil {
		t.Fatal(err)
	}
	want := "Chat: multiline\nHow it stands: waiting for you\nTitle: First line second line\nReplies: none yet\n"
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

func TestRunSessionsRejectsPathLikeSessionID(t *testing.T) {
	for _, id := range []string{"../alpha", "alpha/beta", ".", ".."} {
		var out bytes.Buffer
		if err := runSessions(&out, id, outputFlags{}); err == nil {
			t.Errorf("runSessions(%q) succeeded", id)
		}
	}
}

func TestRunSessionsCanInspectOneSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.SessionFile = dir
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alpha", "beta"} {
		if err := store.Save(&sessionstore.Session{ID: id, Messages: []sessionstore.Message{}, Operations: []sessionstore.Operation{}}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := runSessions(&out, "beta", outputFlags{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "alpha") || !strings.Contains(out.String(), "beta") {
		t.Errorf("single-session output = %q", out.String())
	}
}

func TestSessionExportImportRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", t.TempDir())
	filesDir := t.TempDir()
	t.Setenv("CERAA_FILES_DIR", filesDir)
	workspace := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.SessionFile = dir
	cfg.WorkspaceRoot = workspace
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	touched := filepath.Join(workspace, "main.go")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(touched, []byte("package main\n"), 0o644); err != nil {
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

	bundle := filepath.Join(t.TempDir(), "alpha.session.tar.gz")
	var out bytes.Buffer
	if err := runSessionExport(&out, &out, "alpha", bundle, true, false, outputFlags{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Fatalf("bundle was not written: %v", err)
	}

	// Wipe the file and the session, then restore both from the bundle.
	if err := os.Remove(touched); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete("alpha"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runSessionImport(&out, bundle, false, outputFlags{}); err != nil {
		t.Fatal(err)
	}
	if !store.Exists("alpha") {
		t.Fatal("the session was not restored")
	}
	if _, err := os.Stat(touched); err != nil {
		t.Fatalf("the associated file was not restored: %v", err)
	}
	if !strings.Contains(out.String(), "alpha") {
		t.Errorf("import output = %q", out.String())
	}
}

// The read commands' machine-friendly views: --json is decodable and --quiet
// is one id per line. Both are additions; the text output is covered above.
func TestRunSessionsJSONAndQuiet(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.SessionFile = dir
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	store, err := sessionstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alpha", "beta"} {
		if err := store.Save(&sessionstore.Session{ID: id, Messages: []sessionstore.Message{}, Operations: []sessionstore.Operation{}}); err != nil {
			t.Fatal(err)
		}
	}

	var jsonOut bytes.Buffer
	if err := runSessions(&jsonOut, "", outputFlags{json: true}); err != nil {
		t.Fatal(err)
	}
	var rows []sessionRow
	if err := json.Unmarshal(jsonOut.Bytes(), &rows); err != nil {
		t.Fatalf("--json output does not decode: %v\n%s", err, jsonOut.String())
	}
	// The package's config cache can carry entries from earlier tests, so
	// this asserts presence, not a count.
	seenJSON := map[string]bool{}
	for _, r := range rows {
		seenJSON[r.ID] = true
	}
	if !seenJSON["alpha"] || !seenJSON["beta"] {
		t.Fatalf("--json rows = %+v", rows)
	}

	var quietOut bytes.Buffer
	if err := runSessions(&quietOut, "", outputFlags{quiet: true}); err != nil {
		t.Fatal(err)
	}
	seenQuiet := map[string]bool{}
	for _, id := range strings.Fields(quietOut.String()) {
		seenQuiet[id] = true
	}
	if !seenQuiet["alpha"] || !seenQuiet["beta"] {
		t.Fatalf("--quiet output = %q", quietOut.String())
	}
}
