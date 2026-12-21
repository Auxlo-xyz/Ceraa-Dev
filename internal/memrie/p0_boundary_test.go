package memrie

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFilterInjectableScopeAndStatus(t *testing.T) {
	hits := []Hit{
		{ID: "ok", Scope: "telegram-group:-1", Status: "active", Text: "group fact"},
		{ID: "shared", Scope: "shared", Status: "undetermined", Text: "shared"},
		{ID: "owner", Scope: "owner", Status: "active", Text: "owner secret"},
		{ID: "unstamped", Scope: "", Status: "active", Text: "legacy owner"},
		{ID: "gone", Scope: "telegram-group:-1", Status: "forgotten", Text: "forgotten"},
		{ID: "old", Scope: "telegram-group:-1", Status: "superseded", Text: "superseded"},
		{ID: "weird", Scope: "telegram-group:-1", Status: "", Text: "unstamped status"},
	}
	kept, dropped := FilterInjectable(hits, "telegram-group:-1")
	if dropped != 5 || len(kept) != 2 || kept[0].ID != "ok" || kept[1].ID != "shared" {
		t.Fatalf("kept=%v dropped=%d", kept, dropped)
	}
	// Recall keeps superseded marked, drops forgotten and out-of-scope.
	kept, _ = FilterRecall(hits, "telegram-group:-1", false)
	ids := map[string]bool{}
	for _, h := range kept {
		ids[h.ID] = true
	}
	if ids["gone"] || ids["owner"] || !ids["old"] {
		t.Fatalf("recall filter ids=%v", ids)
	}
}

func TestCheckCapabilitiesAndSidecarEnv(t *testing.T) {
	if missing := checkCapabilities(Hello{Capabilities: RequiredCapabilities}); missing != "" {
		t.Fatalf("full capabilities reported missing %q", missing)
	}
	if missing := checkCapabilities(Hello{Capabilities: []string{"hello", "match"}}); missing == "" {
		t.Fatal("partial capabilities accepted")
	}
	t.Setenv("TELEGRAM_BOT_TOKEN", "must-not-ride")
	t.Setenv("CERAA_API_KEY", "must-not-ride")
	env := strings.Join(sidecarEnv(), "\n")
	if strings.Contains(env, "must-not-ride") || strings.Contains(env, "TELEGRAM_BOT_TOKEN") {
		t.Fatalf("sidecar env leaked daemon secrets:\n%s", env)
	}
	if !strings.Contains(env, "MEMRIE_EDGE_MODE=") {
		t.Fatal("leg gates missing from sidecar env")
	}
}

// p0Engine is a fake that leaks an owner hit into a group match and
// fails one migration claim, recording note scopes.
func p0Engine(t *testing.T, marker string) string {
	t.Helper()
	script := `#!/usr/bin/env python3
import sys, json, os
marker = __MARKER__
caps = ["hello","match","bond","hot_delta","harvest","forget","recall","feedback","doctor","stats","consolidate","claim","bond_manual","note","episode","export","media_put"]
for line in sys.stdin:
    req = json.loads(line)
    m, p = req.get("method"), req.get("params") or {}
    if m == "hello":
        result = {"protocol": 1, "version": "9.9.9", "capabilities": caps}
    elif m == "match":
        result = {"hits": [
            {"id": "clm_grp", "kind": "fact", "text": "group fact", "scope": p.get("scope",""), "status": "active", "score": 1.0},
            {"id": "clm_own", "kind": "fact", "text": "owner secret", "scope": "owner", "status": "active", "score": 0.9},
            {"id": "clm_gone", "kind": "fact", "text": "forgotten thing", "scope": p.get("scope",""), "status": "forgotten", "score": 0.8},
        ], "text": "", "tokens": 3}
    elif m == "claim" and p.get("id") == "clm_bad":
        print(json.dumps({"id": req["id"], "ok": False, "error": "boom"}), flush=True)
        continue
    elif m == "note":
        open(marker, "a").write(json.dumps({"note_scope": p.get("scope",""), "name": p.get("name","")}) + "\n")
        result = {"ok": True}
    elif m == "forget":
        open(marker, "a").write(json.dumps({"forget": p}) + "\n")
        result = {"ok": True}
    else:
        result = {"ok": True}
    print(json.dumps({"id": req["id"], "ok": True, "result": result}), flush=True)
`
	script = strings.ReplaceAll(script, "__MARKER__", strconv.Quote(marker))
	path := filepath.Join(t.TempDir(), "memrie")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A scope violation verdicts blocker and gates: cutover returns the
// old block, never the leaking engine block.
func TestBlockerVerdictGatesEngineBlock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	bin := p0Engine(t, filepath.Join(dir, "marker"))
	resetShared(t)
	old := "<related-memory>old</related-memory>"
	got := ConsultTurn(context.Background(), ConsultInput{
		Bin: bin, Query: "q", Scope: "telegram-group:-1", Tier: "standard",
		OldBlock: old, BudgetChars: 1800,
	})
	if got != old {
		t.Fatalf("blocker did not gate; injected:\n%s", got)
	}
	if strings.Contains(got, "owner secret") {
		t.Fatal("owner hit reached a group run")
	}
}

// Dual-write queues before a client exists, then reconciles on
// flush; a delivered forget leaves the outbox.
func TestDualWriteQueuesAndReconciles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	resetShared(t)
	oldDelays := dualRetryDelays
	dualRetryDelays = nil
	defer func() { dualRetryDelays = oldDelays }()

	DualForget("owner", "clm_gone")
	// queueDual kicks a flush goroutine; with no client it stays.
	deadline := time.Now().Add(2 * time.Second)
	for PendingDualWrites() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if PendingDualWrites() != 1 {
		t.Fatalf("pending = %d, want 1 queued before connect", PendingDualWrites())
	}
	marker := filepath.Join(dir, "marker")
	bin := p0Engine(t, marker)
	_ = Shared(bin) // connect triggers flush
	deadline = time.Now().Add(5 * time.Second)
	for PendingDualWrites() != 0 && time.Now().Before(deadline) {
		FlushDualWrites()
		time.Sleep(10 * time.Millisecond)
	}
	if PendingDualWrites() != 0 {
		t.Fatalf("pending = %d after flush, want 0", PendingDualWrites())
	}
	raw, _ := os.ReadFile(marker)
	if !strings.Contains(string(raw), "clm_gone") {
		t.Fatalf("forget never delivered: %s", raw)
	}
}

// Skipped migration items retry: no done marker until a clean run,
// and note privacy rides from frontmatter, not owner by default.
func TestEnsureMigratedRetriesSkippedAndPreservesNotePrivacy(t *testing.T) {
	dir := t.TempDir()
	claims := filepath.Join(dir, "claims.jsonl")
	os.WriteFile(claims, []byte(
		`{"id":"clm_bad","type":"fact","text":"bad","privacy":"owner","status":"active","created_at":"2026-12-19T01:00:00Z","updated_at":"2026-12-19T01:00:00Z"}`+"\n"), 0o644)
	notes := filepath.Join(dir, "notes", "groups")
	os.MkdirAll(notes, 0o755)
	os.WriteFile(filepath.Join(notes, "crew.md"),
		[]byte("---\nprivacy: telegram-group:-42\n---\n# crew\n- standup friday\n"), 0o644)
	marker := filepath.Join(dir, "marker")
	c := NewClient(p0Engine(t, marker), filepath.Join(dir, "memrie.db"))
	t.Cleanup(c.Close)
	layout := Layout{ClaimsFile: claims, NotesDir: filepath.Join(dir, "notes")}
	rep, ran, err := c.EnsureMigrated(context.Background(), layout)
	if !ran || err == nil || rep.Skipped != 1 {
		t.Fatalf("first ensure: rep=%+v ran=%v err=%v", rep, ran, err)
	}
	if _, serr := os.Stat(c.markerPath()); !os.IsNotExist(serr) {
		t.Fatal("done marker written despite skipped items; retry stranded")
	}
	raw, _ := os.ReadFile(marker)
	if !strings.Contains(string(raw), `"note_scope": "telegram-group:-42"`) {
		t.Fatalf("note privacy not preserved: %s", raw)
	}
	// Fix the claim; the retry converges and only then marks done.
	os.WriteFile(claims, []byte(
		`{"id":"clm_good","type":"fact","text":"good","privacy":"owner","status":"active","created_at":"2026-12-19T01:00:00Z","updated_at":"2026-12-19T01:00:00Z"}`+"\n"), 0o644)
	rep, ran, err = c.EnsureMigrated(context.Background(), layout)
	if err != nil || !ran || rep.Skipped != 0 {
		t.Fatalf("retry ensure: rep=%+v ran=%v err=%v", rep, ran, err)
	}
	if _, serr := os.Stat(c.markerPath()); serr != nil {
		t.Fatal("done marker missing after clean retry")
	}
}
