package sessionbundle

import (
	"bytes"
	"path/filepath"
	"testing"

	"ceraa/harness/goal"
	"ceraa/harness/sessionstore"
	"ceraa/internal/fazeffi"
	"ceraa/internal/sessiondb"
)

// TestExportImportCarriesGoalWithoutSidecarFile is the same round trip
// with the document store disabled, so the goal store is file-backed
// under its session key and no <id>.goal.json sidecar exists for Export
// to find. It keeps the goal path verified on machines without the faze
// cdylib, where the doc-namespace test below skips.
func TestExportImportCarriesGoalWithoutSidecarFile(t *testing.T) {
	sessiondb.DisableDocs()
	source := newFakeStore(t)
	source.sessions["sess-1"] = &sessionstore.Session{ID: "sess-1"}
	sourceGoals, err := goal.New(source.dir)
	if err != nil {
		t.Fatal(err)
	}
	want := goal.Goal{
		Objective: "keep the plan",
		Status:    goal.StatusActive,
		Todos:     []goal.Todo{{Content: "restore me", Status: goal.TodoPending, Priority: "high"}},
	}
	if _, err := sourceGoals.Save(goal.SessionKey("sess-1"), want); err != nil {
		t.Fatal(err)
	}
	var bundle bytes.Buffer
	manifest, err := Export(source, "sess-1", &bundle, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Sidecars) != 1 || manifest.Sidecars[0] != "sess-1.goal.json" {
		t.Fatalf("manifest sidecars = %v, want the goal listed", manifest.Sidecars)
	}
	target := newFakeStore(t)
	if _, err := Import(target, bytes.NewReader(bundle.Bytes()), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	targetGoals, err := goal.New(target.dir)
	if err != nil {
		t.Fatal(err)
	}
	restored, exists, err := targetGoals.Load(goal.SessionKey("sess-1"))
	if err != nil || !exists || restored.Objective != want.Objective || len(restored.Todos) != 1 {
		t.Fatalf("restored goal = %+v exists=%t err=%v", restored, exists, err)
	}
}

// TestExportImportCarriesGoalFromFazeDocs pins the current storage shape:
// the goal and its plan live in the faze doc namespace, with no
// <id>.goal.json file beside the session. Export must read the document
// and import must write it back under the target directory's namespace,
// or the restored session comes back without its goal.
func TestExportImportCarriesGoalFromFazeDocs(t *testing.T) {
	if err := fazeffi.Load(); err != nil {
		t.Skipf("faze cdylib unavailable: %v", err)
	}
	t.Setenv("CERAA_FAZE_DIR", filepath.Join(t.TempDir(), "faze"))
	if err := sessiondb.Close(); err != nil {
		t.Fatal(err)
	}
	sessiondb.EnableDocs()
	t.Cleanup(func() {
		_ = sessiondb.Close()
		sessiondb.DisableDocs()
	})

	source := newFakeStore(t)
	source.sessions["sess-1"] = &sessionstore.Session{ID: "sess-1", Title: "Goal carrier"}
	sourceGoals, err := goal.New(source.dir)
	if err != nil {
		t.Fatal(err)
	}
	want := goal.Goal{
		Objective: "ship the bundle fix",
		Status:    goal.StatusActive,
		Todos: []goal.Todo{
			{Content: "read the goal from faze", Status: goal.TodoCompleted, Priority: "high"},
			{Content: "restore it on import", Status: goal.TodoInProgress, Priority: "high"},
		},
	}
	saved, err := sourceGoals.Save(goal.SessionKey("sess-1"), want)
	if err != nil {
		t.Fatal(err)
	}

	var bundle bytes.Buffer
	manifest, err := Export(source, "sess-1", &bundle, Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, name := range manifest.Sidecars {
		if name == "sess-1.goal.json" {
			found = true
		}
	}
	if !found {
		t.Fatalf("manifest sidecars = %v, want the goal document listed", manifest.Sidecars)
	}

	target := newFakeStore(t)
	if _, err := Import(target, bytes.NewReader(bundle.Bytes()), ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	targetGoals, err := goal.New(target.dir)
	if err != nil {
		t.Fatal(err)
	}
	restored, exists, err := targetGoals.Load(goal.SessionKey("sess-1"))
	if err != nil || !exists {
		t.Fatalf("restored goal: exists=%t err=%v", exists, err)
	}
	if restored.Objective != want.Objective || restored.Status != want.Status {
		t.Fatalf("restored goal = %+v, want objective and status of %+v", restored, want)
	}
	if len(restored.Todos) != len(want.Todos) || restored.Todos[1].Content != want.Todos[1].Content {
		t.Fatalf("restored plan = %+v, want %+v", restored.Todos, want.Todos)
	}
	if !restored.CreatedAt.Equal(saved.CreatedAt) || !restored.UpdatedAt.Equal(saved.UpdatedAt) {
		t.Fatalf("restored timestamps = %v/%v, want the exported %v/%v",
			restored.CreatedAt, restored.UpdatedAt, saved.CreatedAt, saved.UpdatedAt)
	}
}
