package coordinator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/sessionstore"
)

// Bond consolidation rewrites bond.md in the background. The rendered
// block must stay pinned for a session's prefix epoch, or the rewrite
// lands mid-session in the stable prefix and invalidates the cached
// history. A fold (PrefixRewrites bump) is the refresh point.
func TestBondPinnedPerPrefixEpoch(t *testing.T) {
	dir := t.TempDir()
	bond := filepath.Join(dir, "bond.md")
	t.Setenv("CERAA_BOND_FILE", bond)
	if err := os.WriteFile(bond, []byte("# bond\n- First version rule.\n\n<!-- ceraa:generated-memory -->\n## Detail index\n\n- [groups/group-secret](notes/groups/group-secret.md)\n<!-- /ceraa:generated-memory -->\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: RunnerConfig{SystemPrompt: "STATIC"}}
	sess := &sessionstore.Session{Scope: "owner"}
	first := r.systemPrompt(sess)
	if !strings.Contains(first, "First version") {
		t.Fatalf("bond missing:\n%s", first)
	}
	if strings.Contains(first, "Detail index") || strings.Contains(first, "group-secret") {
		t.Fatalf("detail index leaked into prompt prefix:\n%s", first)
	}
	if err := os.WriteFile(bond, []byte("# bond\n- Second version rule.\n\n<!-- ceraa:generated-memory -->\n## Detail index\n\n- [topics/new](notes/topics/new.md)\n<!-- /ceraa:generated-memory -->\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.systemPrompt(sess); got != first {
		t.Fatalf("bond rewrite moved the prefix mid-epoch:\n%s\n---\n%s", first, got)
	}
	sess.PrefixRewrites++
	if got := r.systemPrompt(sess); !strings.Contains(got, "Second version") || strings.Contains(got, "Detail index") {
		t.Fatalf("bond did not refresh core-only after fold:\n%s", got)
	}
	// Seam: bond inside stable region, date outside.
	full := r.systemPrompt(sess)
	seam := r.systemCacheSeam(sess)
	if !strings.Contains(full[:seam], "Second version") {
		t.Error("bond outside stable prefix")
	}
	if strings.Contains(full[:seam], "<current-date>") {
		t.Error("date inside stable prefix")
	}
	// Group scope never sees bond.
	group := &sessionstore.Session{Scope: "telegram-group:-1001"}
	if got := r.systemPrompt(group); strings.Contains(got, "Second version") {
		t.Fatalf("bond leaked to group:\n%s", got)
	}
}
