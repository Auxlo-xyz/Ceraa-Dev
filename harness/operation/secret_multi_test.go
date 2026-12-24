package operation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/redact"
	"ceraa/internal/secret"
)

// Five credentials ride one command; every value is injected, none comes
// back, and the persisted spec carries names only.
func TestFiveSecretsInjectedAndNeverReturned(t *testing.T) {
	openTestSecretStore(t)
	values := map[string]string{
		"deploy_api": "deploy-api-value-1111", "deploy_db": "deploy-db-value-2222",
		"deploy_sign": "deploy-sign-value-3333", "deploy_reg": "deploy-reg-value-4444",
		"deploy_hook": "deploy-hook-value-5555",
	}
	for name, value := range values {
		if err := secret.SetUser(name, value); err != nil {
			t.Fatal(err)
		}
	}
	redact.ResetLiterals()
	t.Cleanup(redact.ResetLiterals)

	spec := Spec{Type: "run_command_with_secret", Args: map[string]any{
		"command":  `test -n "$API" && test -n "$DB" && test -n "$SIGN" && test -n "$REG" && test -n "$HOOK" && echo "all=$API/$DB/$SIGN/$REG/$HOOK"`,
		"secrets":  []string{"deploy_api", "deploy_db", "deploy_sign", "deploy_reg", "deploy_hook"},
		"env_vars": []string{"API", "DB", "SIGN", "REG", "HOOK"},
	}}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		if strings.Contains(string(encoded), value) {
			t.Fatalf("a value is in the persisted spec: %s", encoded)
		}
	}

	mgr := New(nil)
	mgr.Add(Operation{ID: "rcs5", Spec: spec, Status: StatusPending})
	select {
	case r := <-mgr.Results():
		if r.Status != StatusCompleted {
			t.Fatalf("status %s: %s %s", r.Status, r.Error, r.Output)
		}
		for _, value := range values {
			if strings.Contains(r.Output+r.Error, value) {
				t.Errorf("a value reached the result: %q", r.Output)
			}
		}
		if !r.Redacted {
			t.Error("result must flag redaction when values were scrubbed")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timeout")
	}
}

// Resolution is all-or-nothing: one reserved or unknown name among several
// means the command never runs, so a deployment cannot half-start.
func TestMultiSecretResolutionIsAllOrNothing(t *testing.T) {
	openTestSecretStore(t)
	if err := secret.SetUser("good_one", "good-value-1234"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("ceraa_internal_token", "internal-value-1234"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		secrets []any
	}{
		{"reserved among good", []any{"good_one", "ceraa_internal_token"}},
		{"unknown among good", []any{"good_one", "no_such_secret"}},
		{"over cap", []any{"good_one", "a", "b", "c", "d", "e"}},
	} {
		marker := filepath.Join(t.TempDir(), "ran")
		mgr := New(nil)
		mgr.Add(Operation{ID: "rcs-" + tc.name, Spec: Spec{Type: "run_command_with_secret", Args: map[string]any{
			"command": "touch " + marker,
			"secrets": tc.secrets,
		}}, Status: StatusPending})
		select {
		case r := <-mgr.Results():
			if r.Status != StatusFailed {
				t.Errorf("%s: status %s, want failed", tc.name, r.Status)
			}
			if strings.Contains(r.Output+r.Error, "internal-value-1234") || strings.Contains(r.Output+r.Error, "good-value-1234") {
				t.Errorf("%s: a value reached the error: %q %q", tc.name, r.Output, r.Error)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: timeout", tc.name)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("%s: command ran despite failed resolution", tc.name)
		}
	}
}
