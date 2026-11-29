package telegram

import (
	"context"

	"ceraa/internal/buddyauth"
)

// CodeBuddy and WorkBuddy logins finish on their own: the user approves in
// the browser while the poll runs in the background, and the completion
// switches provider without another tap. One watch serves both products; the
// owner records which product started the flow because the two are separate
// account systems and activating the wrong one spends a good credential on
// the wrong host.

// buddyBeginLogin mints a login flow without polling it. Start reaches the
// network once for the login state; the wait happens in buddyPollLogin.
// Split out so tests can stub the manager without reaching the live service.
var buddyBeginLogin = func(mgr *buddyauth.Manager) (*buddyauth.Flow, error) {
	return mgr.Start(context.Background())
}

// buddyPollLogin blocks until approval, expiry or failure. Split out so tests
// can settle a flow without polling the live service for five minutes.
var buddyPollLogin = func(mgr *buddyauth.Manager, flow *buddyauth.Flow) error {
	return mgr.Poll(context.Background(), flow)
}

func buddyProductFor(id string) buddyauth.Product {
	if id == "workbuddy" {
		return buddyauth.WorkBuddyProduct()
	}
	return buddyauth.BuddyProduct()
}

// buddyNotify posts a buddy outcome to a chat. Indirected so a test can
// observe that the user was actually told, which is the requirement rather
// than only that some internal flag flipped.
var buddyNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// buddyWatcher is the two buddy products' terminal reporting on the shared
// flow plumbing. Every report names the owner's product, never the watcher's
// label, because the products are separate account systems.
var buddyWatcher = &flowWatcher{
	label:    "Buddy",
	registry: &flowRegistry[flowOwner]{},
	notify: func(token string, chatID int64, text string, kb map[string]any) {
		buddyNotify(token, chatID, text, kb)
	},
	keyboard: func(owner flowOwner, signedIn bool) map[string]any {
		return subscriptionStatusKeyboard(owner.productID, owner.productID, owner.productID, signedIn)
	},
	activate: func(token string, chatID int64, owner flowOwner, _ string) {
		activateBuddyProvider(token, chatID, buddyProductFor(owner.productID))
	},
}

// trackBuddyFlow records the owner of a flow so its outcome can be reported.
func trackBuddyFlow(flowID string, chatID int64, activate bool, activeAtStart, productID string) {
	buddyWatcher.trackProduct(flowID, chatID, activate, activeAtStart, productID)
}

func buddyFlowOwnerOf(flowID string) (flowOwner, bool) {
	return buddyWatcher.registry.ownerOf(flowID)
}

func clearBuddyFlow(flowID string) { buddyWatcher.registry.clear(flowID) }

// deliverBuddyTerminal reports one terminal login state to the chat that owns
// it. There is no cancel button on the login message: the approval expires in
// five minutes on its own, and an unhandled cancel callback would be a dead
// button, which is worse than none.
func deliverBuddyTerminal(token string, flowID string, succeeded bool, message string) {
	outcome := flowSucceeded
	if !succeeded {
		outcome = flowFailed
	}
	buddyWatcher.deliverTerminal(token, flowID, "", outcome, message)
}
