package tool

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"ceraa/harness/compaction"
	"ceraa/harness/operation"
)

// fakeMemrieRecall writes a protocol-1 sidecar whose recall
// returns one engine claim and records every recall call in a
// marker file, so routing tests can prove which side served.
func fakeMemrieRecall(t *testing.T, dir string) (bin, marker string) {
	t.Helper()
	marker = filepath.Join(dir, "marker")
	script := `#!/usr/bin/env python3
import sys, json, os
for line in sys.stdin:
    req = json.loads(line)
    m, p = req.get("method"), req.get("params") or {}
    if m == "hello":
        result = {"protocol": 1, "version": "9.9.9", "capabilities": ["hello","match","bond","hot_delta","harvest","forget","recall","feedback","doctor","stats","consolidate","claim","bond_manual","note","episode","export","media_put"]}
    elif m == "recall":
        open(__MARKER__, "a").write("recall\n")
        result = {"scope": p.get("scope", ""), "hits": [
            {"id": "clm_new", "kind": "fact", "text": "engine fact", "scope": p.get("scope", ""), "status": "active", "score": 1.0, "session": "s1", "recorded_at": 1766102400000},
        ]}
    else:
        print(json.dumps({"id": req["id"], "ok": False, "error": "unknown"}), flush=True)
        continue
    print(json.dumps({"id": req["id"], "ok": True, "result": result}), flush=True)
`
	script = strings.ReplaceAll(script, "__MARKER__", strconv.Quote(marker))
	bin = filepath.Join(dir, "memrie")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_MEMRIE_MARKER", marker)
	t.Setenv("CERAA_MEMRIE_BIN", bin)
	return bin, marker
}

func recallMarkerCount(t *testing.T, marker string) int {
	t.Helper()
	raw, err := os.ReadFile(marker)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "recall\n")
}

// TestRecallToolMemrieRouting pins the tool-level contract:
// expressible searches and claim opens follow the engine flag,
// archive-addressing actions stay on the old store in every
// mode, and memrie mode leaves the old archive untouched.
func TestRecallToolMemrieRouting(t *testing.T) {
	dir := t.TempDir()
	writeTestMemory(t, dir, "ses")
	claims := filepath.Join(dir, "claims.jsonl")
	if err := os.WriteFile(claims, []byte(
		`{"id":"clm_old","type":"fact","text":"old stored fact","privacy":"owner","status":"active","created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERAA_CLAIMS_FILE", claims)
	_, marker := fakeMemrieRecall(t, dir)
	tool := &RecallMemoryTool{}
	run := func(args map[string]any) (string, error) {
		base := map[string]any{"memory_dir": dir, "claims_file": claims, "session_id": "ses", "memory_scope": "owner"}
		for k, v := range args {
			base[k] = v
		}
		return tool.Run(operation.Spec{Type: "recall", Args: base})
	}

	// memrie: unspecified-session and all searches serve from
	// the engine; explicit session and filtered searches keep
	// exact archive semantics and never consult it.
	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	out, err := run(map[string]any{"regex": "map"})
	if err != nil || !strings.Contains(out, "clm_new") || strings.Contains(out, "entry 0") {
		t.Fatalf("memrie search: %q %v", out, err)
	}
	out, err = run(map[string]any{"regex": "map", "session": "all"})
	if err != nil || !strings.Contains(out, "clm_new") {
		t.Fatalf("memrie all search: %q %v", out, err)
	}
	before := recallMarkerCount(t, marker)
	out, err = run(map[string]any{"regex": "map", "session": "ses"})
	if err != nil || !strings.Contains(out, "entry 0") {
		t.Fatalf("explicit session search must stay archive: %q %v", out, err)
	}
	out, err = run(map[string]any{"regex": "map", "skip": 1})
	if err != nil || strings.Contains(out, "clm_new") {
		t.Fatalf("filtered search must stay archive: %q %v", out, err)
	}
	if got := recallMarkerCount(t, marker); got != before {
		t.Fatalf("archive searches consulted engine: %d -> %d", before, got)
	}

	// memrie claim open: engine hit serves, engine miss falls
	// back to the old claim instead of reading as gone.
	out, err = run(map[string]any{"claim": "clm_new"})
	if err != nil || !strings.Contains(out, "engine fact") {
		t.Fatalf("memrie claim: %q %v", out, err)
	}
	out, err = run(map[string]any{"claim": "clm_old"})
	if err != nil || !strings.Contains(out, "old stored fact") {
		t.Fatalf("memrie claim fallback: %q %v", out, err)
	}

	// memrie open entry: old archive serves read-only, no
	// opened-credit write lands in the frozen store.
	out, err = run(map[string]any{"entry": 0})
	if err != nil || !strings.Contains(out, "index") {
		t.Fatalf("memrie open: %q %v", out, err)
	}
	if usage := compaction.LoadUsage(dir); len(usage) != 0 {
		t.Fatalf("memrie recall wrote old usage ledger: %v", usage)
	}

	// shadow: old search result returned, engine compared.
	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	before = recallMarkerCount(t, marker)
	out, err = run(map[string]any{"regex": "map", "session": "all"})
	if err != nil || !strings.Contains(out, "entry 0") || strings.Contains(out, "clm_new") {
		t.Fatalf("shadow search must return old: %q %v", out, err)
	}
	if got := recallMarkerCount(t, marker); got != before+1 {
		t.Fatalf("shadow must compare once: %d -> %d", before, got)
	}
	// shadow open still credits the old ranking.
	if _, err := run(map[string]any{"entry": 0}); err != nil {
		t.Fatal(err)
	}
	if usage := compaction.LoadUsage(dir); len(usage) == 0 {
		t.Fatal("shadow open must credit old usage ledger")
	}

	// off: old only, engine never consulted.
	t.Setenv("CERAA_MEMORY_ENGINE", "off")
	before = recallMarkerCount(t, marker)
	out, err = run(map[string]any{"regex": "map", "session": "all"})
	if err != nil || !strings.Contains(out, "entry 0") {
		t.Fatalf("off search: %q %v", out, err)
	}
	out, err = run(map[string]any{"claim": "clm_old"})
	if err != nil || !strings.Contains(out, "old stored fact") {
		t.Fatalf("off claim: %q %v", out, err)
	}
	if got := recallMarkerCount(t, marker); got != before {
		t.Fatalf("off consulted engine: %d -> %d", before, got)
	}
}
