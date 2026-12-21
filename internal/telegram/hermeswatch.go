package telegram

import (
	"ceraa/internal/hermesauth"
	"ceraa/internal/oauthdevice"
)

// The Hermes device login has to finish on its own, the same way Codex does.
//
// The user approves the code on the Nous portal page and then gets on with their
// task. If completion is only noticed by a "Check Login Status" tap, the
// credential arrives with nothing to show for it and the provider never becomes
// active, so the next task silently runs on whatever was selected before. That is
// the failure this whole file exists to prevent.

// hermesProviderID is the provider id the Hermes profile registers under.
const hermesProviderID = "hermes"

// hermesNotify posts a Hermes outcome to a chat. Indirected so a test can
// observe that the user was actually told, which is the requirement rather
// than only that some internal flag flipped.
var hermesNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// hermesWatcher is Hermes's terminal reporting on the shared flow plumbing.
var hermesWatcher = &flowWatcher{
	label:    "Hermes",
	registry: &flowRegistry[flowOwner]{},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		hermesNotify(token, chatID, text, kb)
	},
	keyboard: func(_ flowOwner, signedIn bool) map[string]any {
		return hermesStatusKeyboard(signedIn)
	},
	activate: func(token string, chatID int64, _ flowOwner, flowID string) {
		activateHermesProvider(token, chatID, flowID)
	},
	// The completion sentence names the portal, the way the credential itself
	// is described everywhere else.
	successText: func(flowOwner) string {
		return "✅ Hermes sign-in completed. The Nous Portal credential is stored and ready."
	},
}

// hermesStatusKeyboard is the action row for a Hermes status report.
//
// "Switch to Hermes" and "Sign in again" were both provider:hermes once, so
// both took the activate branch and a signed-in user asking to re-authenticate
// was switched to the provider they were already on, with no login and no
// message saying so. The router has had a distinct :relogin case since it was
// extracted, and subscriptionMenu has always emitted it; only the status
// keyboards were left pointing at the shared callback.
func hermesStatusKeyboard(signedIn bool) map[string]any {
	return subscriptionStatusKeyboard("Hermes", "hermes", "Nous Portal", signedIn)
}

// trackHermesFlow records the owner of a flow so its outcome can be reported.
//
// Without this the callback cannot tell which chat to speak to. A login started
// from the provider menu or from /hermes-login is otherwise invisible to the
// completion path, which is why Hermes had no way to activate on its own.
func trackHermesFlow(flowID string, chatID int64, activate bool, activeAtStart string) {
	hermesWatcher.track(flowID, chatID, activate, activeAtStart)
}

func hermesFlowOwnerOf(flowID string) (flowOwner, bool) {
	return hermesWatcher.registry.ownerOf(flowID)
}

func clearHermesFlow(flowID string) { hermesWatcher.registry.clear(flowID) }

// hermesFlowForChat returns the login flow a chat started.
//
// Scoped to the chat on purpose. ListFlows is every flow on the host, so a status
// reply built from it describes someone else's login: it would report a device
// code belonging to a different chat and answer a question the asker did not
// ask. Mirrors codexFlowForChat.
func hermesFlowForChat(chatID int64) *hermesauth.LoginFlow {
	var found *hermesauth.LoginFlow
	hermesWatcher.registry.forEach(func(flowID string, owner flowOwner) bool {
		if owner.chatID != chatID {
			return true
		}
		flow, err := hermesAuthMgr.Check(flowID)
		if err != nil {
			return true
		}
		found = flow
		return false
	})
	return found
}

// registerHermesCompletion wires the manager's completion callback to the
// reporting below. Called once at startup.
func registerHermesCompletion(token string) {
	hermesAuthMgr.SetOnComplete(func(state hermesauth.TerminalState) {
		deliverHermesTerminal(token, state)
	})
}

// deliverHermesTerminal reports one terminal login state to the chat that owns it.
func deliverHermesTerminal(token string, state hermesauth.TerminalState) {
	hermesWatcher.deliverTerminal(token, state.FlowID, string(state.Status), deviceOutcome(oauthdevice.Status(state.Status)), state.Message)
}
