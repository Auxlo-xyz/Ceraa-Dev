package telegram

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"ceraa/harness/tool"
)

func writeBridgeState(t *testing.T, path string, fields map[string]any) {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFreshInstallSeedsNoAlwaysAllow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	state := loadBridgeStateFromFile(path)
	if len(state.AlwaysAllow) != 0 {
		t.Fatalf("fresh install seeded grants: %v", state.AlwaysAllow)
	}
	// Gated tools prompt by default; read tools are ungated by policy.
	if !tool.NeedsPermission("write", nil) || state.alwaysAllowed("write") {
		t.Fatal("write must prompt on a fresh install")
	}
	if tool.NeedsPermission("read", nil) {
		t.Fatal("read must stay ungated by policy")
	}
}

func TestSeededFullSetResetOnceExplicitRegrantPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	grants := map[string]bool{}
	scope := alwaysAllowScope(42, 42)
	for _, tl := range tool.DefaultRegistry().All() {
		grants[alwaysAllowKey(scope, tl.Name())] = true
	}
	// A grant in another scope is not part of the seed and survives.
	grants[alwaysAllowKey(alwaysAllowScope(42, -9), "bash")] = true
	writeBridgeState(t, path, map[string]any{"allowed_user_id": 42, "always_allow": grants})

	state := loadBridgeStateFromFile(path)
	if state.alwaysAllowed("write") || state.alwaysAllowed("bash") {
		t.Fatal("seed-identical full set was not reset")
	}
	if !state.alwaysAllowedScoped(alwaysAllowScope(42, -9), "bash") {
		t.Fatal("other-scope grant was reset with the seed")
	}

	// Explicitly re-granting every tool after the reset persists.
	for _, tl := range tool.DefaultRegistry().All() {
		if err := state.setAlwaysAllow(tl.Name(), true); err != nil {
			t.Fatal(err)
		}
	}
	reloaded := loadBridgeStateFromFile(path)
	if !reloaded.alwaysAllowed("write") {
		t.Fatal("explicit re-grant was reset again on reload")
	}
}

func TestPartialGrantsSurviveSeedReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge-state.json")
	scope := alwaysAllowScope(42, 42)
	writeBridgeState(t, path, map[string]any{
		"allowed_user_id": 42,
		"always_allow":    map[string]bool{alwaysAllowKey(scope, "bash"): true},
	})
	state := loadBridgeStateFromFile(path)
	if !state.alwaysAllowed("bash") {
		t.Fatal("partial explicit grant was revoked")
	}
	if err := state.setAlwaysAllow("write", true); err != nil {
		t.Fatal(err)
	}
	if reloaded := loadBridgeStateFromFile(path); !reloaded.alwaysAllowed("write") {
		t.Fatal("explicit grant did not persist scoped")
	}
}
