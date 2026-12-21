package internal

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"ceraa/harness/llm"
	"ceraa/internal/memrie"
)

// TestConsolidateMemoryBackgroundModeMatrix pins file
// ownership: off and shadow regenerate bond.md from the old
// store (shadow also runs the engine's DB-only pass), memrie
// runs the engine pass only and leaves bond.md, the index, the
// pages tree and the consolidation state untouched.
func TestConsolidateMemoryBackgroundModeMatrix(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker")
	script := `#!/usr/bin/env python3
import sys, json, os
for line in sys.stdin:
    req = json.loads(line)
    m = req.get("method")
    if m == "hello":
        result = {"protocol": 1, "version": "9.9.9", "capabilities": ["hello","match","bond","hot_delta","harvest","forget","recall","feedback","doctor","stats","consolidate","claim","bond_manual","note","episode","export","media_put"]}
    elif m == "consolidate":
        open(__MARKER__, "a").write("consolidate\n")
        result = {"changed": True, "deduped": 0, "backfilled": 0, "pruned_vectors": 0}
    else:
        print(json.dumps({"id": req["id"], "ok": False, "error": "unknown"}), flush=True)
        continue
    print(json.dumps({"id": req["id"], "ok": True, "result": result}), flush=True)
`
	script = strings.ReplaceAll(script, "__MARKER__", strconv.Quote(marker))
	bin := filepath.Join(root, "memrie-fake")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_MEMRIE_MARKER", marker)
	t.Setenv("CERAA_MEMRIE_BIN", bin)
	// No note-learner model: the old pass stays deterministic.
	for _, key := range []string{
		"CERAA_NOTE_LEARNER", "CERAA_NOTE_LEARNER_URL", "CERAA_NOTE_LEARNER_MODEL", "CERAA_NOTE_LEARNER_KEY",
		"CERAA_PROPOSER_URL", "CERAA_PROPOSER_MODEL", "CERAA_PROPOSER_KEY",
	} {
		t.Setenv(key, "")
	}
	// Run the engine leg synchronously; provisioning and the
	// background goroutine are not what this test pins.
	prev := memrieConsolidationPass
	memrieConsolidationPass = func() {
		memrie.RunConsolidation(context.Background(), bin, func() {})
	}
	t.Cleanup(func() { memrieConsolidationPass = prev })

	consolidations := func() int {
		raw, err := os.ReadFile(marker)
		if err != nil {
			return 0
		}
		return strings.Count(string(raw), "consolidate\n")
	}

	for _, tc := range []struct {
		mode       string
		wantBond   bool
		wantEngine int
	}{
		{"off", true, 0},
		{"shadow", true, 1},
		{"memrie", false, 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := filepath.Join(root, tc.mode)
			notes := filepath.Join(dir, "notes")
			if err := os.MkdirAll(notes, 0o755); err != nil {
				t.Fatal(err)
			}
			claims := filepath.Join(dir, "claims.jsonl")
			if err := os.WriteFile(claims, []byte(
				`{"id":"clm_1","type":"preference","text":"likes direct answers","privacy":"owner","status":"active","created_at":"2026-12-19T00:00:00Z","updated_at":"2026-12-19T00:00:00Z"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			bond := filepath.Join(dir, "bond.md")
			t.Setenv("CERAA_NOTES_DIR", notes)
			t.Setenv("CERAA_CLAIMS_FILE", claims)
			t.Setenv("CERAA_BOND_FILE", bond)
			t.Setenv("CERAA_MEMORY_ENGINE", tc.mode)

			ConsolidateMemoryBackground(llm.ProviderConfig{})

			_, bondErr := os.Stat(bond)
			if tc.wantBond && bondErr != nil {
				t.Fatalf("%s: bond.md not regenerated: %v", tc.mode, bondErr)
			}
			if !tc.wantBond && !os.IsNotExist(bondErr) {
				t.Fatalf("%s: bond.md must stay engine-owned/absent, stat err=%v", tc.mode, bondErr)
			}
			if got := consolidations(); got != tc.wantEngine {
				t.Fatalf("%s: engine consolidations=%d want %d", tc.mode, got, tc.wantEngine)
			}
			if tc.mode == "memrie" {
				// No index/pages scaffolding, no state file: the
				// old tree is frozen exactly as it was.
				for _, p := range []string{
					filepath.Join(notes, "people"),
					filepath.Join(notes, "groups"),
					filepath.Join(notes, "topics"),
					filepath.Join(notes, ".consolidation-state"),
				} {
					if _, err := os.Stat(p); !os.IsNotExist(err) {
						t.Fatalf("memrie consolidation touched %s (err=%v)", p, err)
					}
				}
			}
		})
	}
}
