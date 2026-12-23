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

// fakeEngine writes a python sidecar speaking protocol 1, with
// behaviour baked into the script: the sidecar environment is
// scrubbed, so fakes cannot read test config from env any more.
func fakeEngine(t *testing.T, mode string) string {
	t.Helper()
	script := `#!/usr/bin/env python3
import sys, json, os, time
mode = __MODE__
for line in sys.stdin:
    req = json.loads(line)
    m, p = req.get("method"), req.get("params") or {}
    if mode == "crash":
        sys.exit(3)
    if mode == "hang":
        time.sleep(30)
    if m == "hello":
        proto = 99 if mode == "badproto" else 1
        result = {"protocol": proto, "version": "9.9.9", "capabilities": ["hello","match","bond","hot_delta","harvest","forget","recall","feedback","doctor","stats","consolidate","claim","bond_manual","note","episode","export","media_put"]}
    elif m == "media_put":
        marker = __MARKER__
        if marker:
            open(marker, "a").write(json.dumps(p) + "\n")
        result = {"claim": {"id": "clm_media"}, "media": {"claim_id": "clm_media", "media_kind": p.get("media_kind",""), "content_hash": p.get("content_hash",""), "descriptor": p.get("descriptor",""), "path": p.get("path"), "file_id": p.get("file_id"), "scope": p.get("scope","")}, "deduped": False}
    elif m == "match":
        hits = [{"id": "clm_new", "kind": "fact", "text": "engine fact", "scope": p.get("scope",""), "status": "active", "score": 1.0}]
        if mode == "media":
            hits = [{"id": "clm_media", "kind": "media", "text": "harbour photo at dusk", "scope": p.get("scope",""), "status": "active", "score": 1.0, "media": {"claim_id": "clm_media", "media_kind": "photo", "content_hash": "abc", "descriptor": "harbour photo at dusk", "filename": "harbour.jpg", "path": __MEDIA_PATH__, "file_id": "FILE_ID_1", "album_id": "album-1", "scope": (__MEDIA_SCOPE__ or p.get("scope",""))}}]
        result = {"hits": hits, "text": "", "tokens": 3}
    elif m == "bond":
        result = {"text": "engine bond core", "hash": "abc", "tokens": 4, "watermark": 7}
    elif m == "hot_delta":
        result = {"text": "## Recent hard claims\n- [rule] fresh rule", "tokens": 3, "claims": [{"id": "clm_hot", "kind": "rule", "text": "fresh rule", "status": "active", "scope": p.get("scope","")}]}
    elif m == "claim":
        result = {"claim": {"id": p.get("id","")}, "outcome": {"inserted": True}}
    elif m in ("bond_manual", "note", "episode", "forget"):
        result = {"ok": True, "id": "x"}
    elif m == "recall":
        marker = __MARKER__
        if marker:
            open(marker, "a").write("recall\n")
        hits = [] if mode == "empty" else ([{"id": "clm_media", "kind": "media", "text": "harbour photo at dusk", "scope": p.get("scope",""), "status": "active", "score": 1.0, "source": "telegram", "session": "s1", "recorded_at": 1766102400000, "media": {"claim_id": "clm_media", "media_kind": "photo", "content_hash": "abc", "descriptor": "harbour photo at dusk", "filename": "harbour.jpg", "path": __MEDIA_PATH__, "file_id": "FILE_ID_1", "scope": (__MEDIA_SCOPE__ or p.get("scope",""))}}] if mode == "media" else [
            {"id": "clm_new", "kind": "fact", "text": "engine fact", "scope": p.get("scope",""), "status": "active", "score": 1.0, "source": "harvest", "session": "s1", "recorded_at": 1766102400000},
            {"id": "ep_1", "kind": "episode", "text": "folded summary", "scope": p.get("scope",""), "status": "active", "score": 0.5, "session": "s1", "recorded_at": 1766102400000},
        ])
        result = {"scope": p.get("scope",""), "hits": hits}
    elif m == "consolidate":
        marker = __MARKER__
        if marker:
            open(marker, "a").write("consolidate\n")
        result = {"changed": True, "hash": "h", "deduped": 1, "backfilled": 2, "pruned_vectors": 3}
    elif m == "export":
        os.makedirs(os.path.join(p["path"], "notes", "topics"), exist_ok=True)
        open(os.path.join(p["path"], "claims.jsonl"), "w").write('{"id":"clm_new"}\n')
        open(os.path.join(p["path"], "bond.md"), "w").write("engine bond core\n")
        result = {"exported": "directory", "claims": 1, "notes": 0, "path": p["path"]}
    elif m == "doctor":
        result = {"ok": True, "protocol": 1, "version": "9.9.9"}
    else:
        print(json.dumps({"id": req["id"], "ok": False, "error": "unknown"}), flush=True)
        continue
    print(json.dumps({"id": req["id"], "ok": True, "result": result}), flush=True)
`
	for placeholder, value := range map[string]string{
		"__MODE__":        mode,
		"__MARKER__":      os.Getenv("FAKE_MEMRIE_MARKER"),
		"__MEDIA_PATH__":  os.Getenv("FAKE_MEDIA_PATH"),
		"__MEDIA_SCOPE__": os.Getenv("FAKE_MEDIA_SCOPE"),
	} {
		script = strings.ReplaceAll(script, placeholder, strconv.Quote(value))
	}
	path := filepath.Join(t.TempDir(), "memrie")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testClient(t *testing.T, mode string) *Client {
	t.Helper()
	c := NewClient(fakeEngine(t, mode), filepath.Join(t.TempDir(), "memrie.db"))
	t.Cleanup(c.Close)
	return c
}

func TestMatchBondHotDelta(t *testing.T) {
	c := testClient(t, "ok")
	ctx := context.Background()
	res, err := c.Match(ctx, "q", "owner", "standard", "s1", nil)
	if err != nil || len(res.Hits) != 1 || res.Hits[0].ID != "clm_new" {
		t.Fatalf("match: %+v %v", res, err)
	}
	bond, err := c.Bond(ctx, "owner", "standard")
	if err != nil || bond.Text != "engine bond core" {
		t.Fatalf("bond: %+v %v", bond, err)
	}
	hot, err := c.HotDelta(ctx, "owner", "standard", 0, nil)
	if err != nil || len(hot.Claims) != 1 {
		t.Fatalf("hot: %+v %v", hot, err)
	}
	if st := c.Status(); !st.Running || st.Version != "9.9.9" || st.Protocol != 1 {
		t.Fatalf("status: %+v", st)
	}
}

func TestDegradationAbsentCrashProtocolTimeout(t *testing.T) {
	ctx := context.Background()
	absent := NewClient(filepath.Join(t.TempDir(), "nope"), filepath.Join(t.TempDir(), "db"))
	if _, err := absent.Match(ctx, "q", "owner", "standard", "", nil); err == nil {
		t.Fatal("absent binary must degrade")
	}
	for _, mode := range []string{"crash", "badproto"} {
		c := testClient(t, mode)
		if _, err := c.Match(ctx, "q", "owner", "standard", "", nil); err == nil {
			t.Fatalf("%s must degrade", mode)
		}
		if st := c.Status(); st.Running || st.LastError == "" || st.RetryIn <= 0 {
			t.Fatalf("%s status after failure: %+v", mode, st)
		}
		// Backoff: the next call fails fast, no respawn storm.
		start := time.Now()
		if _, err := c.Match(ctx, "q", "owner", "standard", "", nil); err == nil {
			t.Fatalf("%s backoff call must degrade", mode)
		}
		if time.Since(start) > 500*time.Millisecond {
			t.Fatalf("%s backoff call blocked", mode)
		}
	}
	hang := testClient(t, "hang")
	t.Setenv("CERAA_MEMRIE_TIMEOUT_MS", "200")
	start := time.Now()
	if _, err := hang.Match(ctx, "q", "owner", "standard", "", nil); err == nil {
		t.Fatal("hang must degrade on timeout")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took %s, turn would block", elapsed)
	}
}

func TestShadowDiffAndCutoverAndRollback(t *testing.T) {
	bin := fakeEngine(t, "ok")
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	sharedMu.Lock()
	sharedClient = nil
	sharedMu.Unlock()
	old := "<related-memory>\n- claim clm_old (fact): old fact\n</related-memory>"

	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	got := Consult(context.Background(), bin, "q", "owner", "standard", "s1", old, []string{"clm_old"}, 1800, time.Minute)
	if got != old {
		t.Fatalf("shadow must inject old, got %q", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "memrie-shadow.jsonl"))
	if err != nil || !strings.Contains(string(raw), `"only_old":["clm_old"]`) || !strings.Contains(string(raw), `"only_new":["clm_new"]`) {
		t.Fatalf("shadow diff log: %s %v", raw, err)
	}

	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	got = Consult(context.Background(), bin, "q", "owner", "standard", "s1", old, []string{"clm_old"}, 1800, time.Minute)
	if !strings.Contains(got, "Background that may help with this message:") || !strings.Contains(got, "- engine fact.") || strings.Contains(got, "clm_") {
		t.Fatalf("cutover must inject engine background without ids, got %q", got)
	}
	if bond := BondBlock(context.Background(), bin, "owner", "standard", "<bond>old</bond>", 2600); !strings.Contains(bond, "engine bond core") {
		t.Fatalf("cutover bond: %q", bond)
	}

	// Rollback flag: off never consults the engine.
	t.Setenv("CERAA_MEMORY_ENGINE", "off")
	if got := Consult(context.Background(), bin, "q", "owner", "standard", "s1", old, nil, 1800, 0); got != old {
		t.Fatalf("rollback must inject old, got %q", got)
	}
	if bond := BondBlock(context.Background(), bin, "owner", "standard", "<bond>old</bond>", 2600); bond != "<bond>old</bond>" {
		t.Fatalf("rollback bond: %q", bond)
	}
	if ModeFromEnv() != ModeOff {
		t.Fatal("mode parse")
	}
}

func TestMigrationRoundtrip(t *testing.T) {
	dir := t.TempDir()
	claims := filepath.Join(dir, "claims.jsonl")
	bond := filepath.Join(dir, "bond.md")
	notes := filepath.Join(dir, "notes", "topics")
	sessions := filepath.Join(dir, "sessions")
	for _, d := range []string{notes, sessions} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(claims, []byte(
		`{"id":"clm_1","type":"preference","text":"likes direct answers","privacy":"owner","status":"active","created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:00Z"}`+"\n"+
			`{"id":"clm_2","type":"profile","text":"forgotten thing","privacy":"owner","status":"forgotten","created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:00Z"}`+"\n"), 0o644)
	os.WriteFile(bond, []byte("manual rule one\n\n<!-- ceraa:generated-bond -->\ngenerated core\n<!-- /ceraa:generated-bond -->\n"), 0o644)
	os.WriteFile(filepath.Join(notes, "rust.md"), []byte("# Rust\nnotes body\n"), 0o644)
	os.WriteFile(filepath.Join(sessions, "s1.memory.json"),
		[]byte(`{"session_id":"s1","entries":[{"at":"2026-12-19T00:00:00Z","privacy":"owner","memory":"folded summary"}]}`), 0o644)

	c := testClient(t, "ok")
	layout := Layout{ClaimsFile: claims, BondFile: bond, NotesDir: filepath.Join(dir, "notes"), SessionsDir: sessions}
	rep, ran, err := c.EnsureMigrated(context.Background(), layout)
	if err != nil || !ran || rep.Claims != 2 || rep.Notes != 1 || rep.Episodes != 1 || !rep.Bond {
		t.Fatalf("migrate: %+v ran=%v err=%v", rep, ran, err)
	}
	if _, ran, err := c.EnsureMigrated(context.Background(), layout); err != nil || ran {
		t.Fatalf("second migrate must be a no-op: ran=%v err=%v", ran, err)
	}
	if manual := bondManual(bond); manual != "manual rule one" {
		t.Fatalf("bond manual: %q", manual)
	}
	out := filepath.Join(dir, "export")
	res, err := c.ExportBack(context.Background(), out, "owner")
	if err != nil || res["claims"] != float64(1) {
		t.Fatalf("export: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(out, "bond.md")); err != nil {
		t.Fatal(err)
	}
}
