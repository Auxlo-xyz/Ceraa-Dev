package telegram

import (
	"testing"

	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
)

// Mini App compaction of a group session must carry the group scope
// explicitly, so the summarisation prompt contains no owner bond and
// harvested claims stamp group. The runner config is the seam the
// bond decision reads (coordinator bond is owner-scope only).
func TestMiniAppCompactionCarriesSessionScope(t *testing.T) {
	group := &sessionstore.Session{ID: "tg-123", Scope: "telegram-group:-1001"}
	if got := sessionScope(group); got != config.GroupScope(-1001) {
		t.Fatalf("sessionScope(group) = %q", got)
	}
	rc := webLiveRunnerConfig(webLiveDeps{
		sessionID: group.ID,
		scope:     sessionScope(group),
		cfg:       &config.Config{},
	})
	if rc.Scope != "telegram-group:-1001" {
		t.Fatalf("compaction runner scope = %q, want group (owner here leaks the bond)", rc.Scope)
	}
	// Unstamped, unresolvable: shared-only, never owner.
	if got := sessionScope(&sessionstore.Session{ID: "tg-999"}); got != config.ScopeNone {
		t.Fatalf("sessionScope(unstamped) = %q, want none", got)
	}
	if got := sessionScope(&sessionstore.Session{ID: "-1001"}); got != config.GroupScope(-1001) {
		t.Fatalf("sessionScope(group id) = %q", got)
	}
	if got := sessionScope(&sessionstore.Session{ID: "cli"}); got != config.ScopeOwner {
		t.Fatalf("sessionScope(cli) = %q", got)
	}
}
