package telegram

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/config"
)

// stubLiveModels serves one provider's live list without a credential or
// network, through the same refresh seam production uses.
func stubLiveModels(t *testing.T, providerID string, models []string) *int {
	t.Helper()
	calls := 0
	previous := refreshSubscriptionModels
	refreshSubscriptionModels = func(_ context.Context, subscription string) ([]string, string, error) {
		calls++
		if subscription != subscriptionMarkerFor(providerID) {
			return nil, "none", nil
		}
		llm.SetRefreshedModels(subscription, models, time.Now())
		return models, "live", nil
	}
	t.Cleanup(func() {
		refreshSubscriptionModels = previous
		llm.ClearRefreshedModels()
	})
	return &calls
}

func seedActiveSubq(t *testing.T) {
	t.Helper()
	if err := defaultState.setProviderProfile("subq", config.ProviderProfile{
		URL: "https://example.invalid/v1", Model: "subq-savant-1.4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := defaultState.setProvider("subq"); err != nil {
		t.Fatal(err)
	}
}

func captureKeyboardText(t *testing.T, cap *capture) string {
	t.Helper()
	var parts []string
	cap.mu.Lock()
	defer cap.mu.Unlock()
	for _, call := range cap.calls {
		raw, _ := json.Marshal(call.Body["reply_markup"])
		parts = append(parts, string(raw))
	}
	return strings.Join(parts, "\n")
}

// The reported bug: signed in to Codex with only a subq profile, Switch
// to Codex sent an announcement whose button looped back to itself. It
// now fetches the live list and shows the picker.
func TestCodexActivateWithoutModelPresentsPicker(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	stubLiveModels(t, "codex", []string{"gpt-live-a", "gpt-live-b"})
	cap := beginCapture(t)

	activateCodexProvider("test-token", 42)

	text := cap.text()
	if !strings.Contains(text, "Pick a Codex model") {
		t.Fatalf("activation text = %q, want the picker heading", text)
	}
	if strings.Contains(text, "Signed in to Codex. Pick a model") {
		t.Fatalf("dead-end announcement still sent: %q", text)
	}
	keyboard := captureKeyboardText(t, cap)
	if !strings.Contains(keyboard, "provider:codex:model:gpt-live-a") {
		t.Fatalf("picker keyboard missing live model: %s", keyboard)
	}
	if !strings.Contains(keyboard, "provider:codex:model_manual") {
		t.Fatalf("picker keyboard missing scoped manual entry: %s", keyboard)
	}
	if got := defaultState.provider(); got != "subq" {
		t.Errorf("active provider = %q, want subq until a model is picked", got)
	}
	if _, ok := currentProfile("codex"); ok {
		t.Error("a Codex profile was written before a model was picked")
	}
}

// The shared activation path gets the same picker, and a provider with
// no live list goes straight to scoped manual entry.
func TestSharedActivationWithoutModelPresentsPickerOrManual(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	stubLiveModels(t, "deepseek", []string{"deepseek-live-a"})
	cap := beginCapture(t)

	activateDeepSeekProvider("test-token", 42)
	if text := cap.text(); !strings.Contains(text, "Pick a DeepSeek model") {
		t.Fatalf("deepseek activation text = %q, want picker", text)
	}
	if keyboard := captureKeyboardText(t, cap); !strings.Contains(keyboard, "provider:deepseek:model:deepseek-live-a") {
		t.Fatalf("deepseek picker missing live model: %s", keyboard)
	}

	stubLiveModels(t, "gemini", nil)
	cap2 := beginCapture(t)
	activateGeminiProvider("test-token", 42)
	if text := cap2.text(); !strings.Contains(text, "Type a Gemini model name.") {
		t.Fatalf("gemini activation text = %q, want manual entry", text)
	}
	value, ok := pendingProvider.Load(int64(42))
	if !ok {
		t.Fatal("manual entry draft was not armed")
	}
	defer pendingProvider.Delete(int64(42))
	draft := value.(providerDraft)
	if draft.ID != "gemini" || draft.Stage != "subscription_model" {
		t.Errorf("draft = %+v, want gemini subscription_model", draft)
	}
}

// Picking a model saves it and switches provider in the same tap, with
// the full profile the activation path writes.
func TestPickingSubscriptionModelSwitchesProvider(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	llm.SetRefreshedModels(llm.CodexSubscription, []string{"gpt-live-a"}, time.Now())
	t.Cleanup(llm.ClearRefreshedModels)
	cap := beginCapture(t)

	selectSubscriptionModel("test-token", 42, "codex", "gpt-live-a")

	if got := defaultState.provider(); got != "codex" {
		t.Fatalf("active provider = %q, want codex after pick", got)
	}
	profile, ok := currentProfile("codex")
	if !ok || profile.Model != "gpt-live-a" || profile.URL != llm.CodexBaseURL ||
		profile.Subscription != llm.CodexSubscription || profile.ContextLimit != codexContextLimit {
		t.Errorf("codex profile = %+v, want full activation profile", profile)
	}
	if text := cap.text(); !strings.Contains(text, "Using Codex with model") {
		t.Errorf("confirmation = %q, want one terse Using line", text)
	}
	if sends := cap.sends(); len(sends) != 1 {
		t.Errorf("pick sent %d messages, want one confirmation", len(sends))
	}
}

// Opening Provider, then a subscription, then Model refreshes the live
// list first, so a fresh sign-in does not show an empty menu.
func TestSubscriptionModelMenuRefreshesOnOpen(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	calls := stubLiveModels(t, "codex", []string{"gpt-live-a"})
	cap := beginCapture(t)

	tap(t, "provider:codex:models")

	if *calls == 0 {
		t.Fatal("opening the model menu did not refresh the live list")
	}
	if text := cap.text(); !strings.Contains(text, "Pick a Codex model") {
		t.Fatalf("menu text = %q, want picker heading", text)
	}
	if keyboard := captureKeyboardText(t, cap); !strings.Contains(keyboard, "provider:codex:model:gpt-live-a") {
		t.Fatalf("menu keyboard missing refreshed model: %s", keyboard)
	}
}

// Manual entry from a subscription menu is scoped to that subscription:
// the typed model lands there and switches, never on the active provider.
func TestManualModelEntryScopedToSubscription(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	llm.ClearRefreshedModels()
	pendingProvider.Store(int64(42), providerDraft{ID: "gemini", Stage: "subscription_model"})
	cap := beginCapture(t)

	if !handlePendingInput("test-token", 42, 0, "gemini-typed-model") {
		t.Fatal("manual model input was not consumed")
	}
	if got := defaultState.provider(); got != "gemini" {
		t.Fatalf("active provider = %q, want gemini", got)
	}
	profile, ok := currentProfile("gemini")
	if !ok || profile.Model != "gemini-typed-model" || profile.Subscription != llm.GeminiSubscription {
		t.Errorf("gemini profile = %+v, want typed model saved there", profile)
	}
	subq, _ := currentProfile("subq")
	if subq.Model != "subq-savant-1.4" {
		t.Errorf("active provider model was overwritten: %+v", subq)
	}
	if text := cap.text(); !strings.Contains(text, "Using Gemini with model gemini-typed-model") {
		t.Errorf("confirmation = %q", text)
	}
}

// A typed model that is not on a live list is refused and the picker is
// shown again, rather than saving a model the endpoint rejects.
func TestManualModelEntryValidatesAgainstLiveList(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	stubLiveModels(t, "cline", []string{"live-cline-model"})
	llm.SetRefreshedModels(llm.ClineSubscription, []string{"live-cline-model"}, time.Now())
	pendingProvider.Store(int64(42), providerDraft{ID: "cline", Stage: "subscription_model"})
	cap := beginCapture(t)

	handlePendingInput("test-token", 42, 0, "not-a-cline-model")

	if got := defaultState.provider(); got != "subq" {
		t.Errorf("active provider = %q, want subq after refused model", got)
	}
	if _, ok := currentProfile("cline"); ok {
		t.Error("refused manual model wrote a profile")
	}
	if text := cap.text(); !strings.Contains(text, "not on the Cline list") ||
		!strings.Contains(text, "Pick a Cline model") {
		t.Errorf("refusal text = %q, want reason plus picker", text)
	}
}

// The Mini App sheet backend: activate with no model returns the picker
// data instead of dead-activating, and picking a model saves and
// switches. OpenCode stands in for the signed-in subscriptions because
// its free tier needs no credential in a test.
func TestWebSubscriptionActivateNeedsModelThenPickSwitches(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seedActiveSubq(t)
	stubLiveModels(t, "opencode", []string{"zen-live-a", "zen-live-b"})
	previousOwner := defaultState.AllowedUserID
	defaultState.AllowedUserID = 4242
	t.Cleanup(func() { defaultState.AllowedUserID = previousOwner })
	cap := beginCapture(t)
	action := webSubscriptionAction("test-token")

	flow, err := action("opencode", "activate", "")
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if !flow.NeedsModel || len(flow.Models) != 2 || flow.Active {
		t.Fatalf("activate flow = %+v, want needs_model with live models, not active", flow)
	}
	if got := defaultState.provider(); got != "subq" {
		t.Errorf("active provider = %q, want subq until a model is picked", got)
	}
	if text := cap.text(); strings.Contains(text, "Pick a") {
		t.Errorf("Mini App activate sent a Telegram picker: %q", text)
	}

	if _, err := action("opencode", "model", "not-a-zen-model"); err == nil {
		t.Fatal("model pick outside the live list was accepted")
	}
	flow, err = action("opencode", "model", "zen-live-a")
	if err != nil {
		t.Fatalf("model pick: %v", err)
	}
	if !flow.Active || flow.Model != "zen-live-a" || flow.NeedsModel {
		t.Fatalf("pick flow = %+v, want active with picked model", flow)
	}
	if got := defaultState.provider(); got != "opencode" {
		t.Errorf("active provider = %q, want opencode after pick", got)
	}
	profile, ok := currentProfile("opencode")
	if !ok || profile.Model != "zen-live-a" || profile.Subscription != llm.OpenCodeSubscription {
		t.Errorf("opencode profile = %+v, want picked model saved", profile)
	}
}
