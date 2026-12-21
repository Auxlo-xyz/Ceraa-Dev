package agent

import (
	"testing"

	"ceraa/internal/config"
)

// The shared builder must not default scope to owner: a surface that
// forgets to state its scope gets unresolved, never the owner bond.
func TestBuildSessionRunnerHasNoOwnerScopeDefault(t *testing.T) {
	cfg := &config.Config{}
	if got := BuildSessionRunner(SessionRunnerDeps{Cfg: cfg, SessionID: "tg-1"}).Scope; got != "" {
		t.Fatalf("unstated scope = %q, want unresolved empty", got)
	}
	if got := BuildSessionRunner(SessionRunnerDeps{Cfg: cfg, SessionID: "s", Scope: config.GroupScope(-1001)}).Scope; got != "telegram-group:-1001" {
		t.Fatalf("group scope = %q", got)
	}
	if got := BuildSessionRunner(SessionRunnerDeps{Cfg: cfg, SessionID: "cli", Scope: config.ScopeOwner}).Scope; got != "owner" {
		t.Fatalf("owner scope = %q", got)
	}
}
