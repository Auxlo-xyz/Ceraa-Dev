package coordinator

import (
	"fmt"
	"strings"
	"testing"

	"ceraa/harness/sessionstore"
)

// The environment block rides the stable prefix, pinned per prefix
// epoch like bond: a companion landing or disk filling mid-epoch
// must not move the prefix, a fold refreshes it, and group scope
// never sees host specs.
func TestEnvSnapshotPinnedPerPrefixEpoch(t *testing.T) {
	version := 1
	r := &Runner{
		cfg: RunnerConfig{SystemPrompt: "STATIC"},
		envBlock: func() string {
			return fmt.Sprintf("<environment>\neffective cpu: %d cores\n</environment>", version)
		},
	}
	sess := &sessionstore.Session{Scope: "owner"}
	first := r.systemPrompt(sess)
	if !strings.Contains(first, "effective cpu: 1 cores") {
		t.Fatalf("environment block missing:\n%s", first)
	}
	version = 2
	if got := r.systemPrompt(sess); got != first {
		t.Fatalf("environment change moved the prefix mid-epoch:\n%s\n---\n%s", first, got)
	}
	sess.PrefixRewrites++
	refreshed := r.systemPrompt(sess)
	if !strings.Contains(refreshed, "effective cpu: 2 cores") {
		t.Fatalf("environment did not refresh after fold:\n%s", refreshed)
	}
	// Seam: environment inside the stable region, date outside.
	seam := r.systemCacheSeam(sess)
	if !strings.Contains(refreshed[:seam], "<environment>") {
		t.Error("environment block outside stable prefix")
	}
	if strings.Contains(refreshed[:seam], "<current-date>") {
		t.Error("date inside stable prefix")
	}
	// Group scope never sees host specs.
	group := &sessionstore.Session{Scope: "telegram-group:-1001"}
	if got := r.systemPrompt(group); strings.Contains(got, "<environment>") {
		t.Fatalf("environment block leaked to group:\n%s", got)
	}
}
