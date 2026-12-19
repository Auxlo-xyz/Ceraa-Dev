package memrie

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// resetShared drops the process client so the next Shared call
// spawns fresh with the test's binary, database and fake mode.
func resetShared(t *testing.T) {
	t.Helper()
	sharedMu.Lock()
	if sharedClient != nil {
		sharedClient.Close()
		sharedClient = nil
	}
	sharedMu.Unlock()
	t.Cleanup(func() {
		sharedMu.Lock()
		if sharedClient != nil {
			sharedClient.Close()
			sharedClient = nil
		}
		sharedMu.Unlock()
	})
}

func markerCount(t *testing.T, path, method string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), method+"\n")
}

// TestRecallConsolidationModeMatrix pins the ownership contract:
// off serves and writes old only and never spawns the engine,
// shadow returns the old result byte-identical while the engine
// is consulted (recall compare, DB-only consolidation), memrie
// serves recall from the engine and consolidates there only,
// and degradation falls back to old reads but never to old
// consolidation writes.
func TestRecallConsolidationModeMatrix(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	marker := filepath.Join(dir, "marker")
	t.Setenv("FAKE_MEMRIE_MARKER", marker)
	bin := fakeEngine(t, "ok")
	resetShared(t)
	ctx := context.Background()

	oldSearch := func(called *bool) func() (string, error) {
		return func() (string, error) {
			*called = true
			return "old search clm_old", nil
		}
	}

	// off: old only, engine never consulted.
	t.Setenv("CERAA_MEMORY_ENGINE", "off")
	called := false
	out, err := RecallSearch(ctx, bin, "q", "owner", "standard", oldSearch(&called))
	if err != nil || out != "old search clm_old" || !called {
		t.Fatalf("off search: %q %v called=%v", out, err, called)
	}
	oldRan := false
	RunConsolidation(ctx, bin, func() { oldRan = true })
	if !oldRan || markerCount(t, marker, "recall") != 0 || markerCount(t, marker, "consolidate") != 0 {
		t.Fatalf("off must not spawn engine: oldRan=%v marker recall=%d consolidate=%d",
			oldRan, markerCount(t, marker, "recall"), markerCount(t, marker, "consolidate"))
	}

	// shadow: old result returned unchanged, engine compared;
	// old consolidation owns the files, engine pass also runs.
	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	called = false
	out, err = RecallSearch(ctx, bin, "q", "owner", "standard", oldSearch(&called))
	if err != nil || out != "old search clm_old" || !called {
		t.Fatalf("shadow search must return old unchanged: %q %v called=%v", out, err, called)
	}
	if markerCount(t, marker, "recall") != 1 {
		t.Fatalf("shadow must consult engine once, marker=%d", markerCount(t, marker, "recall"))
	}
	called = false
	out, err = RecallClaim(ctx, bin, "clm_new", "owner", "standard", oldSearch(&called))
	if err != nil || out != "old search clm_old" || !called {
		t.Fatalf("shadow claim must return old unchanged: %q %v", out, err)
	}
	oldRan = false
	RunConsolidation(ctx, bin, func() { oldRan = true })
	if !oldRan || markerCount(t, marker, "consolidate") != 1 {
		t.Fatalf("shadow consolidation: oldRan=%v engine=%d", oldRan, markerCount(t, marker, "consolidate"))
	}

	// memrie: engine serves search and claim, old untouched;
	// consolidation is engine-only.
	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	called = false
	out, err = RecallSearch(ctx, bin, "q", "owner", "standard", oldSearch(&called))
	if err != nil || called || !strings.Contains(out, "clm_new") || !strings.Contains(out, "ep_1") || strings.Contains(out, "clm_old") {
		t.Fatalf("memrie search: %q %v oldCalled=%v", out, err, called)
	}
	called = false
	out, err = RecallClaim(ctx, bin, "clm_new", "owner", "standard", oldSearch(&called))
	if err != nil || called || !strings.Contains(out, "claim clm_new") || !strings.Contains(out, "engine fact") {
		t.Fatalf("memrie claim: %q %v oldCalled=%v", out, err, called)
	}
	// A claim the engine cannot produce falls back to the old
	// store instead of reading as gone.
	called = false
	out, err = RecallClaim(ctx, bin, "clm_missing", "owner", "standard", oldSearch(&called))
	if err != nil || !called || out != "old search clm_old" {
		t.Fatalf("memrie claim miss must fall back: %q %v called=%v", out, err, called)
	}
	oldRan = false
	RunConsolidation(ctx, bin, func() { oldRan = true })
	if oldRan || markerCount(t, marker, "consolidate") != 2 {
		t.Fatalf("memrie consolidation must be engine-only: oldRan=%v engine=%d",
			oldRan, markerCount(t, marker, "consolidate"))
	}

	// Degradation: unresolved binary falls back for reads, but
	// consolidation still never writes the old store.
	called = false
	out, err = RecallSearch(ctx, "", "q", "owner", "standard", oldSearch(&called))
	if err != nil || !called || out != "old search clm_old" {
		t.Fatalf("degraded search must fall back: %q %v called=%v", out, err, called)
	}
	oldRan = false
	RunConsolidation(ctx, "", func() { oldRan = true })
	if oldRan {
		t.Fatal("degraded memrie consolidation must not fall back to old writes")
	}

	// Degradation: dead binary, same contract.
	resetShared(t)
	dead := filepath.Join(dir, "no-such-memrie")
	called = false
	out, err = RecallSearch(ctx, dead, "q", "owner", "standard", oldSearch(&called))
	if err != nil || !called || out != "old search clm_old" {
		t.Fatalf("dead-engine search must fall back: %q %v called=%v", out, err, called)
	}
	oldRan = false
	RunConsolidation(ctx, dead, func() { oldRan = true })
	if oldRan {
		t.Fatal("dead-engine memrie consolidation must not fall back to old writes")
	}
}

// TestRecallEmptyEngineAnswerIsAuthoritative: a healthy engine
// with no hits answers empty in memrie mode; the old store is
// not consulted to paper over the gap.
func TestRecallEmptyEngineAnswerIsAuthoritative(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	bin := fakeEngine(t, "empty")
	resetShared(t)
	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	called := false
	out, err := RecallSearch(context.Background(), bin, "q", "owner", "standard", func() (string, error) {
		called = true
		return "old", nil
	})
	if err != nil || called || out != "No match in stored memory." {
		t.Fatalf("empty engine answer: %q %v oldCalled=%v", out, err, called)
	}
}

// TestRecallShadowOldErrorUnchanged: shadow comparison never
// rewrites the old outcome, including its error.
func TestRecallShadowOldErrorUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	bin := fakeEngine(t, "ok")
	resetShared(t)
	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	want := errors.New("bad pattern")
	out, err := RecallSearch(context.Background(), bin, "q", "owner", "standard", func() (string, error) {
		return "", want
	})
	if out != "" || !errors.Is(err, want) {
		t.Fatalf("shadow old error: %q %v", out, err)
	}
}

// TestHotDeltaBondModeMatrix pins reconciliation ownership:
// shadow/off/degradation keep the old delta block and its shown
// ids, cutover replaces it with the engine block and ids.
func TestHotDeltaBondModeMatrix(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CERAA_CLAIMS_FILE", filepath.Join(dir, "claims.jsonl"))
	bin := fakeEngine(t, "ok")
	resetShared(t)
	ctx := context.Background()
	old := "<hot-delta>old</hot-delta>"
	since := time.UnixMilli(1000)

	t.Setenv("CERAA_MEMORY_ENGINE", "off")
	if block, ids := HotDeltaBlock(ctx, bin, "owner", "standard", since, nil, old); block != old || ids != nil {
		t.Fatalf("off hot delta: %q %v", block, ids)
	}
	t.Setenv("CERAA_MEMORY_ENGINE", "shadow")
	if block, ids := HotDeltaBlock(ctx, bin, "owner", "standard", since, nil, old); block != old || ids != nil {
		t.Fatalf("shadow hot delta must keep old block and ids: %q %v", block, ids)
	}
	if bond := BondBlock(ctx, bin, "owner", "standard", "<bond>old</bond>", 2600); bond != "<bond>old</bond>" {
		t.Fatalf("shadow bond must keep old: %q", bond)
	}
	t.Setenv("CERAA_MEMORY_ENGINE", "memrie")
	block, ids := HotDeltaBlock(ctx, bin, "owner", "standard", since, nil, old)
	if !strings.Contains(block, "fresh rule") || len(ids) != 1 || ids[0] != "clm_hot" {
		t.Fatalf("memrie hot delta: %q %v", block, ids)
	}
	resetShared(t)
	if block, ids := HotDeltaBlock(ctx, filepath.Join(dir, "dead"), "owner", "standard", since, nil, old); block != old || ids != nil {
		t.Fatalf("degraded hot delta must keep old block and ids: %q %v", block, ids)
	}
}
