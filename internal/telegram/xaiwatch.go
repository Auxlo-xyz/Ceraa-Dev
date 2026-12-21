package telegram

import (
	"sync"

	"ceraa/internal/oauthdevice"
	"ceraa/internal/xaiauth"
)

// The xAI device login has to finish on its own, like Codex and Hermes do.
//
// The user approves the code on accounts.x.ai and then gets on with their task.
// Without a completion callback the credential arrives silently and the provider
// never activates, so the next message runs on whatever was selected before.

// xaiLogin owns the device-login manager and persists the token on success.
//
// Built on first use, not at package init: xaiauth.NewLogin discovers the
// issuer's OIDC document over the network, so an eager value added one HTTP
// round trip (~120ms) to every command and held offline starts until the
// client timeout. Discovery still runs when a sign-in actually starts, and its
// failure already falls back to the known-good endpoint constants.
var xaiLogin = sync.OnceValue(func() *xaiauth.Login { return xaiauth.NewLogin(nil) })

// xaiNotify posts an xAI outcome to a chat. Indirected so a test can observe
// that the user was actually told, which is the requirement rather than only
// that some internal flag flipped.
var xaiNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// xaiWatcher is xAI's terminal reporting on the shared flow plumbing.
var xaiWatcher = &flowWatcher{
	label:    "xAI",
	registry: &flowRegistry[flowOwner]{},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		xaiNotify(token, chatID, text, kb)
	},
	keyboard: func(_ flowOwner, signedIn bool) map[string]any {
		return xaiStatusKeyboard(signedIn)
	},
	activate: func(token string, chatID int64, _ flowOwner, flowID string) {
		activateXaiProvider(token, chatID, flowID)
	},
}

// trackXaiFlow records the owner of a flow so its outcome can be reported.
func trackXaiFlow(flowID string, chatID int64, activate bool, activeAtStart string) {
	xaiWatcher.track(flowID, chatID, activate, activeAtStart)
}

func xaiFlowOwnerOf(flowID string) (flowOwner, bool) {
	return xaiWatcher.registry.ownerOf(flowID)
}

func clearXaiFlow(flowID string) { xaiWatcher.registry.clear(flowID) }

// registerXaiCompletion wires the manager's completion callback to the reporting.
func registerXaiCompletion(token string) {
	xaiLogin().Manager().SetOnComplete(func(snapshot oauthdevice.Snapshot) {
		deliverXaiTerminal(token, snapshot)
	})
}

// deliverXaiTerminal reports one terminal login state to the chat that owns it.
// xaiStatusKeyboard is the action row for an xAI status report.
func xaiStatusKeyboard(signedIn bool) map[string]any {
	return subscriptionStatusKeyboard("xAI", "xai", "xAI", signedIn)
}

func deliverXaiTerminal(token string, snapshot oauthdevice.Snapshot) {
	xaiWatcher.deliverTerminal(token, snapshot.ID, string(snapshot.Status), deviceOutcome(snapshot.Status), snapshot.Message)
}
