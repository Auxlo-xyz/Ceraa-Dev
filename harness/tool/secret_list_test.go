package tool

import (
	"path/filepath"
	"strings"
	"testing"

	"ceraa/harness/operation"
	"ceraa/internal/secret"
)

// operationSpecForTest runs the spec the way the tool itself translates it, so the
// test exercises the real shape rather than one built by hand.
func operationSpecForTest(t *testing.T) operation.Spec {
	t.Helper()
	spec, err := (&ListSecretsTool{}).Translate(nil)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	return spec
}

func TestListSecretsShowsNamesButNeverValues(t *testing.T) {
	dir := t.TempDir()
	if err := secret.Init(filepath.Join(dir, "key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatalf("init store: %v", err)
	}

	// A user secret, and the credentials Ceraa's own providers hold. The
	// provider names are the ones that were exposed: no reserved prefix covered
	// gemini or workbuddy, so list_secrets used to name them.
	const value = "ghp_supersecretvalue"
	if err := secret.SetUser("GitHub_token", value); err != nil {
		t.Fatalf("set user secret: %v", err)
	}
	for _, name := range []string{
		"ceraa_minimax_api_key",
		"gemini_access_token",
		"workbuddy_access_token",
		"buddy_access_token",
	} {
		if err := secret.Set(name, "internal-value-not-for-the-model"); err != nil {
			t.Fatalf("set internal secret %s: %v", name, err)
		}
	}

	out, err := (&ListSecretsTool{}).Run(operationSpecForTest(t))
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if !strings.Contains(out, "GitHub_token") {
		t.Errorf("the user secret name is missing from the listing:\n%s", out)
	}
	// Length and date are a fingerprint; the model-facing listing
	// carries names only.
	if strings.Contains(out, "chars") || strings.Contains(out, "added ") {
		t.Errorf("the listing carries length or date:\n%s", out)
	}

	// The name is discoverable; the value is not, in any form.
	if strings.Contains(out, value) {
		t.Error("the listing contains the secret value")
	}
	if strings.Contains(out, "internal-value-not-for-the-model") {
		t.Error("the listing contains an internal secret value")
	}
	// A reserved name is Ceraa's own provider credential. Enumerating it would let
	// the model aim run_command_with_secret at it.
	for _, name := range []string{
		"ceraa_minimax_api_key",
		"gemini_access_token",
		"workbuddy_access_token",
		"buddy_access_token",
	} {
		if strings.Contains(out, name) {
			t.Errorf("the listing exposes the internal secret name %q", name)
		}
	}
}

func TestListSecretsEmptyStore(t *testing.T) {
	dir := t.TempDir()
	if err := secret.Init(filepath.Join(dir, "key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatalf("init store: %v", err)
	}
	out, err := (&ListSecretsTool{}).Run(operationSpecForTest(t))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "No user secrets") {
		t.Errorf("an empty store should say so plainly, got:\n%s", out)
	}
}

func TestListSecretsQueryReturnsTopFiveSimilar(t *testing.T) {
	dir := t.TempDir()
	if err := secret.Init(filepath.Join(dir, "key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatalf("init store: %v", err)
	}
	for _, name := range []string{
		"github_token", "github_token_a", "github_token_b", "github_token_c",
		"github_token_d", "github_token_e", "github_token_f", "unrelated_thing",
	} {
		if err := secret.SetUser(name, "value-for-"+name); err != nil {
			t.Fatalf("set %s: %v", name, err)
		}
	}
	if err := secret.Set("ceraa_github_token", "internal-value"); err != nil {
		t.Fatalf("set internal: %v", err)
	}

	spec, err := (&ListSecretsTool{}).Translate(map[string]any{"query": "github_tokn"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	out, err := (&ListSecretsTool{}).Run(spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, `5 stored secret(s) similar to "github_tokn":`) {
		t.Errorf("query listing should cap at five similar names:\n%s", out)
	}
	if strings.Count(out, "\n- ") != 5 {
		t.Errorf("query listing should show exactly five lines:\n%s", out)
	}
	if !strings.Contains(out, "- github_token\n") {
		t.Errorf("the closest name should be listed:\n%s", out)
	}
	if strings.Contains(out, "ceraa_github_token") || strings.Contains(out, "unrelated_thing") {
		t.Errorf("reserved or unrelated names leaked into the similar list:\n%s", out)
	}
	if strings.Contains(out, "added ") || strings.Contains(out, "chars") {
		t.Errorf("listed secrets carry length or date:\n%s", out)
	}

	// A query nothing resembles says so instead of dumping the store.
	spec, err = (&ListSecretsTool{}).Translate(map[string]any{"query": "zzzzzz"})
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	out, err = (&ListSecretsTool{}).Run(spec)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "No stored secret names are similar") {
		t.Errorf("no-match query should say so plainly:\n%s", out)
	}

	// Without a query the full listing is unchanged.
	out, err = (&ListSecretsTool{}).Run(operationSpecForTest(t))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "8 stored secret(s):") || !strings.Contains(out, "unrelated_thing") {
		t.Errorf("full listing without a query changed:\n%s", out)
	}
}
