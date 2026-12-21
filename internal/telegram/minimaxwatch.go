package telegram

import (
	"ceraa/internal/minimaxauth"
	"ceraa/internal/oauthdevice"
)

// The MiniMax device login has to finish on its own, like Codex and Hermes do.
//
// The user approves the code on accounts.x.ai and then gets on with their task.
// Without a completion callback the credential arrives silently and the provider
// never activates, so the next message runs on whatever was selected before.

// minimaxLogin owns the device-login manager and persists the token on success.
//
// Global region. A Chinese account needs its own manager, since the two are
// separate account systems and a credential does not work on the other's host.
var minimaxLogin = minimaxauth.NewLogin(minimaxauth.RegionGlobal, nil)

// minimaxNotify posts a MiniMax outcome to a chat. Indirected so a test can
// observe that the user was actually told, which is the requirement rather
// than only that some internal flag flipped.
var minimaxNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// minimaxWatcher is MiniMax's terminal reporting on the shared flow plumbing.
var minimaxWatcher = &flowWatcher{
	label:    "MiniMax",
	registry: &flowRegistry[flowOwner]{},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		minimaxNotify(token, chatID, text, kb)
	},
	keyboard: func(_ flowOwner, signedIn bool) map[string]any {
		return minimaxStatusKeyboard(signedIn)
	},
	activate: func(token string, chatID int64, _ flowOwner, flowID string) {
		activateMinimaxProvider(token, chatID, flowID)
	},
}

// trackMinimaxFlow records the owner of a flow so its outcome can be reported.
func trackMinimaxFlow(flowID string, chatID int64, activate bool, activeAtStart string) {
	minimaxWatcher.track(flowID, chatID, activate, activeAtStart)
}

func minimaxFlowOwnerOf(flowID string) (flowOwner, bool) {
	return minimaxWatcher.registry.ownerOf(flowID)
}

func clearMinimaxFlow(flowID string) { minimaxWatcher.registry.clear(flowID) }

// registerMiniMaxCompletion wires the manager's completion callback to the reporting.
func registerMinimaxCompletion(token string) {
	minimaxLogin.Manager().SetOnComplete(func(snapshot oauthdevice.Snapshot) {
		deliverMinimaxTerminal(token, snapshot)
	})
}

// deliverMinimaxTerminal reports one terminal login state to the chat that owns it.
// minimaxStatusKeyboard is the action row for a MiniMax status report.
func minimaxStatusKeyboard(signedIn bool) map[string]any {
	return subscriptionStatusKeyboard("MiniMax", "minimax", "MiniMax", signedIn)
}

func deliverMinimaxTerminal(token string, snapshot oauthdevice.Snapshot) {
	minimaxWatcher.deliverTerminal(token, snapshot.ID, string(snapshot.Status), deviceOutcome(snapshot.Status), snapshot.Message)
}
