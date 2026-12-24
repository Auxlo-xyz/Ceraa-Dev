package tool

import (
	"reflect"
	"strings"
	"testing"
)

// A deployment needing several credentials gets them in one call, up to
// five, with the legacy single-secret shape unchanged.
func TestRunCommandWithSecretTranslatesUpToFive(t *testing.T) {
	tool := &RunCommandWithSecretTool{}
	spec, err := tool.Translate(map[string]any{
		"command":  "deploy",
		"secrets":  []any{"api-key", "db_pass", "signing", "registry", "webhook"},
		"env_vars": []any{"API_KEY", "", "SIGNING_KEY", "REGISTRY_TOKEN", "WEBHOOK_SECRET"},
	})
	if err != nil {
		t.Fatalf("translate five: %v", err)
	}
	if got, want := spec.Args["secrets"], []string{"api-key", "db_pass", "signing", "registry", "webhook"}; !reflect.DeepEqual(got, want) {
		t.Errorf("secrets = %v, want %v", got, want)
	}
	if got, want := spec.Args["env_vars"], []string{"API_KEY", "DB_PASS", "SIGNING_KEY", "REGISTRY_TOKEN", "WEBHOOK_SECRET"}; !reflect.DeepEqual(got, want) {
		t.Errorf("env_vars = %v, want %v (blank defaults from the secret name)", got, want)
	}
	if _, ok := spec.Args["secret"]; ok {
		t.Errorf("multi spec also carries legacy secret: %v", spec.Args)
	}

	// Legacy and array forms combine, still capped in total.
	spec, err = tool.Translate(map[string]any{
		"command": "deploy", "secret": "first", "secrets": []any{"second"},
	})
	if err != nil {
		t.Fatalf("translate combined: %v", err)
	}
	if got, want := spec.Args["secrets"], []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Errorf("combined secrets = %v, want %v", got, want)
	}

	// One credential keeps the original spec shape.
	spec, err = tool.Translate(map[string]any{"command": "deploy", "secrets": []any{"only-one"}})
	if err != nil {
		t.Fatalf("translate one via array: %v", err)
	}
	if spec.Args["secret"] != "only-one" || spec.Args["env_var"] != "ONLY_ONE" {
		t.Errorf("single spec = %v, want legacy secret/env_var", spec.Args)
	}
}

func TestRunCommandWithSecretRejectsOverCapAndCollisions(t *testing.T) {
	tool := &RunCommandWithSecretTool{}
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"six", map[string]any{"command": "x", "secrets": []any{"a", "b", "c", "d", "e", "f"}}, "at most 5"},
		{"legacy plus five", map[string]any{"command": "x", "secret": "a", "secrets": []any{"b", "c", "d", "e", "f"}}, "at most 5"},
		{"none", map[string]any{"command": "x"}, "at least one"},
		{"env mismatch", map[string]any{"command": "x", "secrets": []any{"a", "b"}, "env_vars": []any{"A"}}, "one for one"},
		{"duplicate env", map[string]any{"command": "x", "secrets": []any{"a", "b"}, "env_vars": []any{"SAME", "SAME"}}, "its own env_var"},
		{"duplicate default env", map[string]any{"command": "x", "secrets": []any{"api-key", "api_key"}}, "its own env_var"},
		{"bad env", map[string]any{"command": "x", "secrets": []any{"a"}, "env_vars": []any{"not valid"}}, "environment variable name"},
		{"non-string secret", map[string]any{"command": "x", "secrets": []any{42}}, "must be a string"},
	}
	for _, tc := range cases {
		if _, err := tool.Translate(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want containing %q", tc.name, err, tc.want)
		}
	}

	props, _ := tool.Schema()["properties"].(map[string]any)
	for _, key := range []string{"secrets", "env_vars"} {
		prop, _ := props[key].(map[string]any)
		if prop["type"] != "array" || prop["maxItems"] != 5 {
			t.Errorf("%s schema = %v, want array capped at five", key, prop)
		}
	}
	if required, _ := tool.Schema()["required"].([]string); len(required) != 1 || required[0] != "command" {
		t.Errorf("required = %v, want command only so secrets-only calls validate", required)
	}
}

// Permission: the command scan is unchanged, malformed lists ask, and a
// remembered grant binds to the exact credential set.
func TestSecretCommandPermissionBindsCredentialSet(t *testing.T) {
	read := map[string]any{"command": "gh api user", "secrets": []any{"a", "b"}}
	if NeedsPermission("run_command_with_secret", read) {
		t.Error("read-shaped multi-secret command asks")
	}
	network := map[string]any{"command": "curl https://example.com", "secrets": []any{"a", "b"}}
	if !NeedsPermission("run_command_with_secret", network) {
		t.Error("network multi-secret command does not ask")
	}
	overCap := map[string]any{"command": "gh api user", "secrets": []any{"a", "b", "c", "d", "e", "f"}}
	if !NeedsPermission("run_command_with_secret", overCap) {
		t.Error("over-cap secret list does not ask")
	}

	key := PermissionKey("run_command_with_secret", map[string]any{"command": "curl x", "secrets": []any{"b", "a"}})
	same := PermissionKey("run_command_with_secret", map[string]any{"command": "curl y", "secret": "a", "secrets": []any{"b"}, "env_vars": []any{"B"}})
	if key != same {
		t.Errorf("same credential set keys differ: %q vs %q", key, same)
	}
	other := PermissionKey("run_command_with_secret", map[string]any{"command": "curl x", "secrets": []any{"a", "c"}})
	if key == other {
		t.Error("different credential set shares a grant key")
	}
	if key == "run_command_with_secret" || strings.Contains(key, "a\x00") {
		t.Errorf("grant key leaks or is bare: %q", key)
	}
	if Grantable("run_command_with_secret") {
		t.Error("secret command is board-grantable under the bare name, but grants bind to credential sets")
	}
}
