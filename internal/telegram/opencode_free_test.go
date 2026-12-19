package telegram

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/config"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/secret"
)

// telegramCapture stands in for the Telegram API so the send surface can be
// seen from a test the way callback_test does. Bodies come back in call order:
// every test here makes its calls synchronously, so the handler has finished
// for one call before the next begins.
type telegramCapture struct {
	bodies []string
}

func newTelegramCapture(t *testing.T) *telegramCapture {
	t.Helper()
	cap := &telegramCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw, err := io.ReadAll(r.Body); err == nil && strings.Contains(string(raw), `"text"`) {
			var body struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(raw, &body)
			cap.bodies = append(cap.bodies, body.Text)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":7}}`))
	}))
	t.Cleanup(server.Close)
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	t.Cleanup(func() { telegramAPIBase = oldBase })
	return cap
}

// The not-signed-in branch of the entry point must land on the free tier, not
// on the key prompt. The keyless grant is what the CLI itself serves on with
// no account, and the profile it writes has to be the one the request resolves
// through: public route, whitelist model.
func TestOpenCodeEntryWithoutModelDoesNotInventOne(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	newTelegramCapture(t)
	openCodeEntryPoint("test-token", 42)
	if _, ok := currentProfile(llm.OpenCodeSubscription); ok {
		t.Fatal("OpenCode entry invented a profile/model without a configured choice")
	}
}

// The activator keeps a stored model that the free whitelist serves: activation
// is not a model picker, and a user's existing choice is not a bug.
func TestOpenCodeFreeActivationKeepsConfiguredModel(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	if err := defaultState.setProviderProfile(llm.OpenCodeSubscription, config.ProviderProfile{
		URL: llm.OpenCodePublicBaseURL, Model: "space-bunny-free",
		Subscription: llm.OpenCodeSubscription,
	}); err != nil {
		t.Fatal(err)
	}

	newTelegramCapture(t)
	activateOpenCodePublicProvider("test-token", 42, "")

	profile, _ := currentProfile(llm.OpenCodeSubscription)
	if profile.Model != "space-bunny-free" {
		t.Errorf("Model = %q, want space-bunny-free kept from the stored profile", profile.Model)
	}
}

// A configured/manual model is preserved; no baked whitelist replaces it.
func TestOpenCodeFreeActivationKeepsManualModel(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	if err := defaultState.setProviderProfile(llm.OpenCodeSubscription, config.ProviderProfile{URL: llm.OpenCodeBaseURL, Model: "manual-model", Subscription: llm.OpenCodeSubscription}); err != nil {
		t.Fatal(err)
	}
	newTelegramCapture(t)
	activateOpenCodePublicProvider("test-token", 42, "")
	profile, _ := currentProfile(llm.OpenCodeSubscription)
	if profile.Model != "manual-model" || profile.URL != llm.OpenCodePublicBaseURL {
		t.Errorf("profile = %+v, want manual model on public route", profile)
	}
}

// A keyed grant keeps the whole catalog: with a stored key the whitelist check
// must not fire, or a paying user would be told free-tier rules.
func TestOpenCodeModelPickKeepsTheCatalogWithAKey(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	openCodeSecretStore(t)
	if err := opencodeauth.Save(opencodeauth.Credential{APIKey: "zk-catalog"}); err != nil {
		t.Fatal(err)
	}

	newTelegramCapture(t)
	llm.SetRefreshedModels(llm.OpenCodeSubscription, []string{"configured-opencode-model"}, time.Now())
	t.Cleanup(llm.ClearRefreshedModels)
	selectSubscriptionModel("test-token", 42, "opencode", "configured-opencode-model")

	profile, ok := currentProfile(llm.OpenCodeSubscription)
	if !ok {
		t.Fatal("the keyed pick wrote no profile")
	}
	if profile.Model != "configured-opencode-model" {
		t.Errorf("Model = %q, want %q accepted under the keyed grant", profile.Model, "configured-opencode-model")
	}
}

// And the same pick without a key is refused before it is written: the
// resolution path would put a keyed id on the public route and answer 401 on
// the first task, the exact failure a user cannot debug from error text.
// The refusal test needs a keyed-only id, so it uses big-pickle; a model on
// both whitelists, like space-bunny-free, is legitimately accepted free.
func TestOpenCodeModelPickRestrictsTheFreeGrant(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	// An owned store rather than whatever the suite left loaded: a previous
	// test's key is exactly the grant whose reuse this test catches, so it
	// must begin with none.
	openCodeSecretStore(t)

	selectSubscriptionModel("test-token", 42, "opencode", "big-pickle")

	if _, ok := currentProfile(llm.OpenCodeSubscription); ok {
		t.Error("a keyed-only id was written without a key to serve it")
	}
}

// openCodeSecretStore initializes the encrypted store under a temp directory,
// replacing any store a previous test left loaded, so a test owns its grant.
func openCodeSecretStore(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := secret.Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatalf("secret store: %v", err)
	}
}
