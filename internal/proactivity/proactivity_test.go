package proactivity

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/followthrough"
)

func seedItem(t *testing.T, registry string, item followthrough.Item) followthrough.Item {
	t.Helper()
	created, err := followthrough.NewStore(registry, followthrough.DefaultPolicy()).CreateItem(item)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func TestDigestLinesDedupesNotifiedAndHonoursOffSwitch(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "")
	ready := seedItem(t, registry, followthrough.Item{
		OwnerScope: "owner", Title: "Ship the fix", State: followthrough.StateReady,
		SourceKind: followthrough.SourceGoal, SourceID: "session:s1",
	})
	seedItem(t, registry, followthrough.Item{
		OwnerScope: "telegram-group:-100", Title: "Group work", State: followthrough.StateReady,
	})
	now := time.Now()
	lines := DigestLines("morning", now)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Ready to look at:") || !strings.Contains(joined, "- Ship the fix") {
		t.Fatalf("digest lines missing ready owner item: %q", joined)
	}
	if strings.Contains(joined, "Group work") {
		t.Fatalf("group item leaked into owner digest: %q", joined)
	}

	// Once the item's digest fingerprint was notified, the same state
	// never repeats in a later digest.
	store := followthrough.NewStore(registry, followthrough.DefaultPolicy())
	if _, err := store.UpdateItem(ready.ID, "test", func(cur *followthrough.Item) error {
		cur.LastNotifiedPrint = followthrough.DigestFingerprint(*cur)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if lines := DigestLines("morning", now); len(lines) != 0 {
		t.Fatalf("notified item repeated in digest: %q", lines)
	}

	t.Setenv("CERAA_PROACTIVITY", "off")
	if lines := DigestLines("morning", now); lines != nil {
		t.Fatalf("proactivity off returned digest lines: %q", lines)
	}
	if ctx := SessionContext("owner", "s1"); ctx != "" {
		t.Fatalf("proactivity off returned session context: %q", ctx)
	}
}

func TestSessionContextScopeBound(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "followthrough.json")
	t.Setenv("CERAA_FOLLOWTHROUGH_FILE", registry)
	t.Setenv("CERAA_PROACTIVITY", "")
	seedItem(t, registry, followthrough.Item{
		OwnerScope: "owner", SessionID: "s1", Title: "Ship the fix",
		State: followthrough.StateWatching, BlockerSummary: "waiting on the runner",
		SourceKind: followthrough.SourceGoal, SourceID: "session:s1",
	})
	ctx := SessionContext("owner", "s1")
	if !strings.Contains(ctx, "Things still open from earlier:") || !strings.Contains(ctx, "Ship the fix") ||
		!strings.Contains(ctx, "waiting on a change") {
		t.Fatalf("session context missing item: %q", ctx)
	}
	if len(ctx) > followthrough.DefaultPolicy().SessionContextCap {
		t.Fatalf("session context over cap: %d bytes", len(ctx))
	}
	for _, scope := range []string{"", "none", "shared", "telegram-group:-100"} {
		if ctx := SessionContext(scope, "s1"); ctx != "" {
			t.Fatalf("scope %q saw owner item: %q", scope, ctx)
		}
	}
	if ctx := SessionContext("owner", "other-session"); ctx != "" {
		t.Fatalf("other session saw the item: %q", ctx)
	}
}
