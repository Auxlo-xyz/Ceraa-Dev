package telegram

import (
	"strings"
	"testing"

	"ceraa/internal/telegram/menus"
)

// The sheet backend refuses unknown subscriptions and actions, and status
// never carries credential material.
func TestWebSubscriptionActionGuards(t *testing.T) {
	isolateState(t)
	previousOwner := defaultState.AllowedUserID
	defaultState.AllowedUserID = 4242
	t.Cleanup(func() { defaultState.AllowedUserID = previousOwner })
	action := webSubscriptionAction("test-token")
	if _, err := action("nope", "status", ""); err == nil {
		t.Fatal("unknown subscription accepted")
	}
	if _, err := action("codex", "explode", ""); err == nil {
		t.Fatal("unknown action accepted")
	}
	flow, err := action("opencode", "status", "")
	if err != nil {
		t.Fatalf("opencode status: %v", err)
	}
	if flow.ID != "opencode" || flow.Label != "OpenCode Zen" {
		t.Fatalf("flow = %#v", flow)
	}
	if _, err := action("claude", "paste", ""); err == nil {
		t.Fatal("empty paste accepted")
	}
	if _, err := action("claude", "paste", "code"); err == nil ||
		!strings.Contains(err.Error(), "no Claude sign-in is waiting") {
		t.Fatalf("paste without flow err = %v", err)
	}
}

// /hub remains the chat fallback after the keyboard retirement: the hub
// menu still renders its inline keyboard with provider entries.
func TestHubFallbackStillRenders(t *testing.T) {
	cap := beginCapture(t)
	sendHub("test-token", 1)
	sends := cap.sends()
	if len(sends) != 1 {
		t.Fatalf("hub sent %d messages, want 1", len(sends))
	}
	markup, _ := sends[0].Body["reply_markup"].(map[string]any)
	if _, ok := markup["inline_keyboard"]; !ok {
		t.Fatalf("hub lost its inline keyboard: %#v", sends[0].Body["reply_markup"])
	}
	if carriesReplyKeyboard(sends[0].Body) {
		t.Fatal("hub carries the retired reply keyboard")
	}
	if len(menus.All) == 0 {
		t.Fatal("hub menu list is empty")
	}
}

// Hermes is a device login like xAI/Codex: the sheet state must carry the
// verification URL and user code, or the UI has no sign-in page link to show.
func TestHermesSubscriptionFlowStateCarriesSignInLink(t *testing.T) {
	isolateState(t)
	t.Setenv("HERMES_HOME", t.TempDir())
	manager := stubHermesManager(t)
	flow := waitForHermesSuccess(t, manager)
	previousOwner := defaultState.AllowedUserID
	defaultState.AllowedUserID = 4242
	t.Cleanup(func() { defaultState.AllowedUserID = previousOwner })
	trackHermesFlow(flow.ID, 4242, true, "")
	defer clearHermesFlow(flow.ID)

	state := subscriptionFlowState("hermes")
	if state.VerificationURL != "https://portal.example/device" {
		t.Fatalf("verification_url = %q, want Hermes sign-in page", state.VerificationURL)
	}
	if state.UserCode != "UC-1234" {
		t.Fatalf("user_code = %q, want UC-1234", state.UserCode)
	}
}
