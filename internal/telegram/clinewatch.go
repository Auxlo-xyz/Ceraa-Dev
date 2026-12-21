package telegram

import (
	"ceraa/internal/clineauth"
	"ceraa/internal/oauthdevice"
)

// The Cline device login has to finish on its own, like Codex and Hermes do.
//
// The user approves the code on accounts.x.ai and then gets on with their task.
// Without a completion callback the credential arrives silently and the provider
// never activates, so the next message runs on whatever was selected before.

// clineLogin owns the device-login manager and persists the token on success.
var clineLogin = clineauth.NewLogin(nil)

// clineNotify posts a Cline outcome to a chat. Indirected so a test can
// observe that the user was actually told, which is the requirement rather
// than only that some internal flag flipped.
var clineNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// clineWatcher is Cline's terminal reporting on the shared flow plumbing.
var clineWatcher = &flowWatcher{
	label:    "Cline",
	registry: &flowRegistry[flowOwner]{},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		clineNotify(token, chatID, text, kb)
	},
	keyboard: func(_ flowOwner, signedIn bool) map[string]any {
		return clineStatusKeyboard(signedIn)
	},
	activate: func(token string, chatID int64, _ flowOwner, flowID string) {
		activateClineProvider(token, chatID, flowID)
	},
}

// trackClineFlow records the owner of a flow so its outcome can be reported.
func trackClineFlow(flowID string, chatID int64, activate bool, activeAtStart string) {
	clineWatcher.track(flowID, chatID, activate, activeAtStart)
}

func clineFlowOwnerOf(flowID string) (flowOwner, bool) {
	return clineWatcher.registry.ownerOf(flowID)
}

func clearClineFlow(flowID string) { clineWatcher.registry.clear(flowID) }

// registerClineCompletion wires the manager's completion callback to the reporting.
func registerClineCompletion(token string) {
	clineLogin.Manager().SetOnComplete(func(snapshot oauthdevice.Snapshot) {
		deliverClineTerminal(token, snapshot)
	})
}

// deliverClineTerminal reports one terminal login state to the chat that owns it.
// clineStatusKeyboard is the action row for a Cline status report.
func clineStatusKeyboard(signedIn bool) map[string]any {
	return subscriptionStatusKeyboard("Cline", "cline", "Cline", signedIn)
}

func deliverClineTerminal(token string, snapshot oauthdevice.Snapshot) {
	clineWatcher.deliverTerminal(token, snapshot.ID, string(snapshot.Status), deviceOutcome(snapshot.Status), snapshot.Message)
}
