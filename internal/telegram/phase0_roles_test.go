package telegram

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ceraa/harness/permission"
	"ceraa/harness/tool"
	"ceraa/internal/config"
)

func TestMemberRegistryRestricted(t *testing.T) {
	cfg := &config.Config{}
	registry := telegramRegistryForActor(cfg, "prompt", -1001, runActor{userID: 99, restricted: true})
	// Assert against the real registry, not the removal list itself:
	// a renamed tool (edit_line -> edit) must fail here, not pass by
	// iterating a stale list of names nothing registers.
	for _, name := range []string{"list_secrets", "run_command_with_secret", "schedule", "send_media", "tg_react", "one", "mcp_use", "write", "edit", "goal", "forget", "question"} {
		if _, ok := registry.Get(name); ok {
			t.Fatalf("restricted registry still carries %s", name)
		}
	}
	ownerAll := telegramRegistryForActor(cfg, "prompt", 1, runActor{userID: 1})
	if _, ok := ownerAll.Get("edit"); !ok {
		t.Fatal("owner registry lost edit; the member assertion above proves nothing")
	}
	for _, kept := range []string{"bash", "read", "webfetch", "websearch", "recall", "subagent", "research"} {
		if _, ok := registry.Get(kept); !ok {
			t.Fatalf("restricted registry lost %s", kept)
		}
	}
	for _, tl := range registry.All() {
		for _, r := range tl.Name() {
			if r == '.' {
				t.Fatalf("restricted registry carries mcp tool %s", tl.Name())
			}
		}
	}
	owner := telegramRegistryForActor(cfg, "prompt", 1, runActor{userID: 1})
	for _, name := range []string{"list_secrets", "run_command_with_secret", "schedule", "write", "one"} {
		if _, ok := owner.Get(name); !ok {
			t.Fatalf("owner registry lost %s", name)
		}
	}
}

func TestMemberBashAlwaysGated(t *testing.T) {
	member := needsAuthorizationFor(runActor{userID: 99, restricted: true})
	if !member("bash", map[string]any{"command": "ls"}) {
		t.Fatal("member bash ls not gated")
	}
	owner := needsAuthorizationFor(runActor{userID: 1})
	if owner("bash", map[string]any{"command": "ls"}) {
		t.Fatal("owner bash ls gated, behavior changed")
	}
	if !tool.NeedsPermission("write", nil) {
		t.Fatal("shared gate changed")
	}
}

func TestMemberBashAllowAlwaysNeverRecorded(t *testing.T) {
	actor := runActor{userID: 99, restricted: true}
	scope := alwaysAllowScope(actor.userID, -9)
	permission.Default.AllowAlwaysScoped(scope, "bash")
	defer permission.Default.ClearAlwaysScoped(scope, "bash")
	authorize := authorizeToolFor("phase0-session", -9, actor, "")
	result := make(chan bool, 1)
	go func() {
		allowed, err := authorize(context.Background(), "phase0-req", "bash", map[string]any{"command": "ls"})
		result <- err == nil && allowed
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !permission.Default.IsPending("phase0-session", "phase0-req") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !permission.Default.Answer("phase0-session", "phase0-req", permission.DecisionAllowAlways) {
		t.Fatal("member bash did not park despite a recorded grant")
	}
	if !<-result {
		t.Fatal("member bash not allowed after owner approval")
	}
	if defaultState.alwaysAllowedScoped(scope, "bash") {
		t.Fatal("member bash allow-always persisted")
	}
}

func TestAlwaysAllowMigrationOwnerPrivateOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge-state.json")
	raw, _ := json.Marshal(map[string]any{
		"allowed_user_id": 42,
		"always_allow":    map[string]bool{"bash": true, "write": true},
	})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	state := loadBridgeStateFromFile(path)
	if !state.alwaysAllowedScoped(alwaysAllowScope(42, 42), "bash") {
		t.Fatal("legacy grant did not migrate to owner-private")
	}
	for _, scope := range []string{alwaysAllowScope(42, -9), alwaysAllowScope(99, -9), ""} {
		if state.alwaysAllowedScoped(scope, "bash") {
			t.Fatalf("legacy grant leaked into scope %q", scope)
		}
	}
	if _, plain := state.AlwaysAllow["bash"]; plain {
		t.Fatal("plain legacy key survived migration")
	}
}
