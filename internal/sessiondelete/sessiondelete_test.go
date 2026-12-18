package sessiondelete

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/compaction"
	"ceraa/harness/goal"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
	"ceraa/harness/snapshot"
	"ceraa/internal/config"
	"ceraa/internal/paths"
	"ceraa/internal/sessiontombstone"
	"ceraa/internal/testsupport"
)

func TestMain(m *testing.M) { testsupport.Main(m) }

func saveSession(t *testing.T, store *sessionstore.Store, id, parent, text string) {
	t.Helper()
	sess := &sessionstore.Session{
		ID: id, Version: 2, ParentID: parent,
		Messages: []sessionstore.Message{{Role: "user", Content: text}},
	}
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
}

func writeMemory(t *testing.T, dir, id, text string) {
	t.Helper()
	raw, err := json.Marshal(compaction.MemoryFile{
		SessionID: id,
		Entries: []compaction.MemoryEntry{
			{Seq: 1, At: time.Now(), Privacy: config.PrivacyOwner, Memory: text},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".memory.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCascadeDeleteRemovesDerivedAndKeepsOtherSession(t *testing.T) {
	root := t.TempDir()
	sessionDir := filepath.Join(root, "sessions")
	notesDir := filepath.Join(root, "notes")
	claimsFile := filepath.Join(root, "claims.jsonl")
	schedulerFile := filepath.Join(root, "scheduler.json")
	store, err := sessionstore.New(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	saveSession(t, store, "parent", "", "zqxparent secret launch code")
	saveSession(t, store, "parent-sub-explore-1-99", "parent", "zqxchild findings")
	saveSession(t, store, "other", "", "zqxother keep me")
	writeMemory(t, sessionDir, "parent", "zqxparent compacted memory")
	writeMemory(t, sessionDir, "parent-sub-explore-1-99", "zqxchild compacted memory")
	writeMemory(t, sessionDir, "other", "zqxother compacted memory")

	// Claims: one sole-provenance, one shared with the other session.
	if _, _, err := config.AddClaim(claimsFile, config.Claim{
		Type: config.ClaimPreference, Text: "zqxparent prefers violet relays",
		SessionID: "parent", Source: "remember",
	}); err != nil {
		t.Fatal(err)
	}
	shared := config.Claim{
		Type: config.ClaimPreference, Text: "shared fact about amber relays",
		SessionID: "parent", Source: "remember",
	}
	if _, _, err := config.AddClaim(claimsFile, shared); err != nil {
		t.Fatal(err)
	}
	shared.SessionID = "other"
	if _, _, err := config.AddClaim(claimsFile, shared); err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.AddClaim(claimsFile, config.Claim{
		Type: config.ClaimPreference, Text: "zqxother prefers amber relays",
		SessionID: "other", Source: "remember",
	}); err != nil {
		t.Fatal(err)
	}

	// Notes: one sole bullet, one shared bullet, one other bullet.
	for _, up := range []config.NoteUpdate{
		{SessionID: "parent", Decisions: []string{"zqxparent deploy uses violet relay", "shared note bullet about relays"}},
		{SessionID: "other", Decisions: []string{"shared note bullet about relays", "zqxother deploy uses amber relay"}},
	} {
		if err := config.UpsertNote(notesDir, "proj", up); err != nil {
			t.Fatal(err)
		}
	}

	goalStore, err := goal.New(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := goalStore.Save(goal.SessionKey("parent"), goal.Goal{Objective: "zqxparent goal"}); err != nil {
		t.Fatal(err)
	}
	if _, err := goalStore.Save(goal.SessionKey("other"), goal.Goal{Objective: "zqxother goal"}); err != nil {
		t.Fatal(err)
	}

	jobs, err := scheduler.New(schedulerFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range []scheduler.Job{
		{ID: "job-parent", Prompt: "zqxparent job", SessionID: "parent", Interval: time.Hour},
		{ID: "job-child", Prompt: "zqxchild job", SessionID: "parent-sub-explore-1-99", Interval: time.Hour},
		{ID: "job-other", Prompt: "zqxother job", SessionID: "other", Interval: time.Hour},
	} {
		if err := jobs.Add(job); err != nil {
			t.Fatal(err)
		}
	}

	// Snapshots: stamped parent, stamped other, legacy unstamped.
	snapDir := paths.SnapshotDir(sessionDir)
	snaps, err := snapshot.New(snapDir)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "file.txt")
	if err := os.WriteFile(target, []byte("zqxparent snapshot content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := snaps.CaptureNamedForSession(target, "parent"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("zqxother snapshot content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := snaps.CaptureNamedForSession(target, "other"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := snaps.CaptureNamed(target); err != nil {
		t.Fatal(err)
	}

	// Spooled tool output keyed by session hash.
	spool := filepath.Join(sessionDir, ".state", "tool-output", sessiontombstone.Key("parent"), "run_1", "op.txt")
	if err := os.MkdirAll(filepath.Dir(spool), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spool, []byte("zqxparent tool output"), 0o600); err != nil {
		t.Fatal(err)
	}

	deleted, err := Delete(Options{
		Store: store, SchedulerFile: schedulerFile,
		ClaimsFile: claimsFile, NotesDir: notesDir,
	}, "parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted = %v, want parent and child", deleted)
	}

	// Sessions gone, other intact.
	if store.Exists("parent") || store.Exists("parent-sub-explore-1-99") {
		t.Fatal("deleted session still exists")
	}
	if !store.Exists("other") {
		t.Fatal("other session was deleted")
	}

	// Recall and search find nothing deleted, other still answers.
	out, err := compaction.SearchAllMemories(sessionDir, "zqxparent")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "zqxparent") {
		t.Fatalf("recall still surfaces deleted memory:\n%s", out)
	}
	out, err = compaction.SearchAllMemories(sessionDir, "zqxchild")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "zqxchild") {
		t.Fatalf("recall still surfaces child memory:\n%s", out)
	}
	out, err = compaction.SearchAllMemories(sessionDir, "zqxother")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "zqxother") {
		t.Fatalf("other memory lost:\n%s", out)
	}

	// Injection matching finds nothing deleted.
	for _, q := range []string{"zqxparent compacted memory", "zqxchild compacted memory"} {
		matches := compaction.MatchMemories(sessionDir, config.MemoryQuery{
			Primary: q, CurrentSession: "other", PrivacyScope: config.PrivacyOwner,
		})
		for _, m := range matches {
			if strings.Contains(m.Doc.Memory, "zqxparent") || strings.Contains(m.Doc.Memory, "zqxchild") {
				t.Fatalf("injection match surfaces deleted memory: %+v", m.Doc)
			}
		}
	}
	claimMatches := config.MatchClaims(claimsFile, config.MemoryQuery{
		Primary: "zqxparent prefers violet relays", PrivacyScope: config.PrivacyOwner,
	})
	for _, m := range claimMatches {
		if strings.Contains(m.Claim.Text, "zqxparent") {
			t.Fatalf("injection match surfaces deleted claim: %+v", m.Claim)
		}
	}
	noteMatches := config.MatchNotes(notesDir, config.MemoryQuery{
		Primary: "zqxparent deploy violet relay", PrivacyScope: config.PrivacyOwner,
	})
	for _, m := range noteMatches {
		if strings.Contains(m.Note.Body, "zqxparent") {
			t.Fatalf("injection match surfaces deleted note: %s", m.Note.Body)
		}
	}

	// Claim log physically scrubbed; shared claim kept with other provenance.
	raw, err := os.ReadFile(claimsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "zqxparent") {
		t.Fatalf("claim log still holds deleted text:\n%s", raw)
	}
	if !strings.Contains(string(raw), "shared fact about amber relays") {
		t.Fatal("shared claim was scrubbed")
	}
	claims, err := config.LoadClaims(claimsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range claims {
		for _, id := range config.ClaimSessions(c) {
			if id == "parent" {
				t.Fatalf("claim %q still carries deleted provenance", c.Text)
			}
		}
	}

	// Note bullets: sole gone, shared and other kept.
	noteRaw, err := os.ReadFile(filepath.Join(notesDir, "proj.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(noteRaw), "zqxparent") {
		t.Fatalf("note still holds deleted bullet:\n%s", noteRaw)
	}
	if !strings.Contains(string(noteRaw), "shared note bullet") || !strings.Contains(string(noteRaw), "zqxother") {
		t.Fatalf("note lost shared or other bullet:\n%s", noteRaw)
	}

	// Goal gone, other kept.
	if _, ok, err := goalStore.Load(goal.SessionKey("parent")); err != nil || ok {
		t.Fatalf("parent goal still loads: ok=%v err=%v", ok, err)
	}
	if g, ok, err := goalStore.Load(goal.SessionKey("other")); err != nil || !ok || g.Objective != "zqxother goal" {
		t.Fatalf("other goal lost: %+v ok=%v err=%v", g, ok, err)
	}

	// Jobs: parent and child gone, other kept.
	remaining, err := jobs.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].ID != "job-other" {
		t.Fatalf("remaining jobs = %+v", remaining)
	}

	// Snapshots: parent capture gone, other and legacy kept.
	entries, err := snaps.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("snapshot entries = %d, want other plus legacy", len(entries))
	}
	for _, e := range entries {
		if e.SessionID == "parent" || strings.Contains(string(e.Content), "zqxparent") {
			t.Fatalf("deleted snapshot retained: %+v", e)
		}
	}

	// Tool output spool gone.
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("tool output spool retained: %v", err)
	}

	// Tombstone blocks async resurrection.
	if _, _, err := config.AddClaim(claimsFile, config.Claim{
		Type: config.ClaimPreference, Text: "zqxparent resurrects",
		SessionID: "parent", Source: "compaction",
	}); err == nil {
		t.Fatal("claim writer resurrected deleted session")
	}
	if err := config.UpsertNote(notesDir, "proj", config.NoteUpdate{
		SessionID: "parent", Decisions: []string{"zqxparent resurrects in notes"},
	}); err != nil {
		t.Fatal(err)
	}
	noteRaw, _ = os.ReadFile(filepath.Join(notesDir, "proj.md"))
	if strings.Contains(string(noteRaw), "resurrects") {
		t.Fatal("note writer resurrected deleted session")
	}
}

func TestCascadeDeleteRefusesRunningSession(t *testing.T) {
	root := t.TempDir()
	store, err := sessionstore.New(filepath.Join(root, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	saveSession(t, store, "busy", "", "hello")
	release, err := store.AcquireRun("busy")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = Delete(Options{
		Store:         store,
		SchedulerFile: filepath.Join(root, "scheduler.json"),
		ClaimsFile:    filepath.Join(root, "claims.jsonl"),
		NotesDir:      filepath.Join(root, "notes"),
	}, "busy")
	if err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("delete of running session: err=%v", err)
	}
	if !store.Exists("busy") {
		t.Fatal("running session was deleted")
	}
}
