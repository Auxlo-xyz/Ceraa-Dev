package coordinator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// A correction landing after the bond snapshot must ride the tail
// overlay, never move the stable prefix, inject once, and reconcile
// away at the next fold refresh.
func TestHotDeltaTailNotPrefix(t *testing.T) {
	dir := t.TempDir()
	bond := filepath.Join(dir, "bond.md")
	claims := filepath.Join(dir, "claims.jsonl")
	t.Setenv("CERAA_BOND_FILE", bond)
	t.Setenv("CERAA_CLAIMS_FILE", claims)
	if err := os.WriteFile(bond, []byte("# bond\n- Old rule.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: RunnerConfig{SystemPrompt: "STATIC"}}
	sess := &sessionstore.Session{Scope: "owner"}
	first := r.systemPrompt(sess)
	seam := r.systemCacheSeam(sess)
	if hot := r.hotDeltaBlock(sess, "owner"); hot != "" {
		t.Fatalf("hot delta before any correction:\n%s", hot)
	}
	// Correction lands mid-epoch.
	sess.BondSnapshotAt = ptrTime(time.Now().UTC().Add(-time.Minute))
	if _, _, err := config.AddClaim(claims, config.Claim{
		Type: config.ClaimConstraint, Text: "Never deploy on Fridays.",
		Source: "remember", Privacy: config.PrivacyOwner,
	}); err != nil {
		t.Fatal(err)
	}
	hot := r.hotDeltaBlock(sess, "owner")
	if !strings.Contains(hot, "Never deploy on Fridays") {
		t.Fatalf("correction missing from overlay:\n%s", hot)
	}
	if got := r.systemPrompt(sess); got != first {
		t.Fatalf("prefix moved mid-epoch:\n%s\n---\n%s", first, got)
	}
	if strings.Contains(first[:seam], "hot-delta") {
		t.Fatal("overlay inside stable prefix")
	}
	// Once per epoch.
	if again := r.hotDeltaBlock(sess, "owner"); again != "" {
		t.Fatalf("overlay re-injected:\n%s", again)
	}
	// Fold reconciles: snapshot refresh clears shown and watermark.
	sess.PrefixRewrites++
	_ = r.systemPrompt(sess)
	if len(sess.HotDeltaShown) != 0 {
		t.Fatalf("shown not cleared at fold: %v", sess.HotDeltaShown)
	}
	if hot := r.hotDeltaBlock(sess, "owner"); hot != "" {
		t.Fatalf("overlay survived reconciliation:\n%s", hot)
	}
	// Group scope never sees the owner correction.
	group := &sessionstore.Session{Scope: "telegram-group:-1001"}
	_ = r.hotDeltaBlock(group, "telegram-group:-1001") // baseline
	group.BondSnapshotAt = ptrTime(time.Now().UTC().Add(-time.Hour))
	if hot := r.hotDeltaBlock(group, "telegram-group:-1001"); strings.Contains(hot, "Fridays") {
		t.Fatalf("owner correction leaked to group:\n%s", hot)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
