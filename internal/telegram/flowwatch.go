package telegram

import (
	"strconv"
	"strings"
	"sync"

	"ceraa/internal/logger"
	"ceraa/internal/oauthdevice"
)

// flowOwner records which chat started a sign-in and what it wanted from it.
// One struct serves every provider, because every provider asks the same three
// questions of a login: who started it, did they ask to switch, and what was
// active when they did.
type flowOwner struct {
	chatID int64
	// activate means this chat asked for the provider to become active once the
	// credential lands. A login started only to check status does not set it,
	// and the outcome is then reported without switching provider unasked.
	activate bool
	// activeAtStart is the provider that was selected when this sign-in began,
	// so the completion can tell whether the switch it was asked to make is
	// still wanted. Read by the caller before the flow starts; see
	// flowactivation.go for why that read belongs there.
	activeAtStart string
	// productID distinguishes the two buddy products, which are separate
	// account systems: activating the wrong one spends a good credential on
	// the wrong host. Empty for every other provider.
	productID string
}

// flowRegistry tracks one provider's in-flight sign-ins. The device providers
// key by flow id; the paste-back providers key by chat id and carry their flow
// object in the owner, so the value type is generic.
//
// Nothing is read on track: the owner is stored in one map write, because the
// login may already have finished and be waiting for an owner to talk to.
type flowRegistry[T any] struct{ flows sync.Map }

// track records the owner of a flow. An empty key is ignored: a flow that
// surfaces without an id could never be delivered to, and storing it under ""
// would let the next idless flow overwrite it.
func (r *flowRegistry[T]) track(key string, owner T) {
	if key == "" {
		return
	}
	r.flows.Store(key, owner)
}

// ownerOf reports the owner of a flow.
func (r *flowRegistry[T]) ownerOf(key string) (T, bool) {
	var zero T
	value, ok := r.flows.Load(key)
	if !ok {
		return zero, false
	}
	owner, ok := value.(T)
	return owner, ok
}

// clear forgets a flow once its outcome has been reported, so a repeated
// callback cannot post the same outcome twice.
func (r *flowRegistry[T]) clear(key string) { r.flows.Delete(key) }

// forEach walks the live flows.
func (r *flowRegistry[T]) forEach(fn func(key string, owner T) bool) {
	r.flows.Range(func(key, value any) bool {
		owner, ok := value.(T)
		if !ok {
			return true
		}
		id, _ := key.(string)
		return fn(id, owner)
	})
}

// chatKey is the registry key for the paste-back providers, which track one
// flow per chat at a time.
func chatKey(chatID int64) string { return strconv.FormatInt(chatID, 10) }

// flowOutcome is the terminal state of a login, named once for every auth
// package that can report one. The device and paste-back providers all spell
// their states "succeeded", "failed" and "canceled"; the shared reporting
// works on the idea, not the spelling.
type flowOutcome int

const (
	flowSucceeded flowOutcome = iota
	flowFailed
	flowCanceled
)

// deviceOutcome maps an auth package's status string to the shared outcome.
// oauthdevice, hermesauth and codexauth use the same three values.
func deviceOutcome(status oauthdevice.Status) flowOutcome {
	switch status {
	case oauthdevice.StatusSucceeded:
		return flowSucceeded
	case oauthdevice.StatusFailed:
		return flowFailed
	default:
		return flowCanceled
	}
}

// signInFailureText is the one plain line for a failed sign-in. The
// provider message can carry codes, endpoints, and raw storage errors,
// so it goes to the log and only the plain cause reaches the chat.
func signInFailureText(name, message string) string {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "expired"), strings.Contains(lower, "timed out"), strings.Contains(lower, "timeout"):
		return "❌ That " + name + " sign-in link expired before it was approved. Nothing was saved. Start again from Provider."
	case strings.Contains(lower, "could not save"), strings.Contains(lower, "save login"), strings.Contains(lower, "storage"):
		return "❌ You signed in to " + name + ", but I could not save it here. Try again from Provider."
	case strings.Contains(lower, "denied"), strings.Contains(lower, "cancelled"), strings.Contains(lower, "canceled"), strings.Contains(lower, "rejected"):
		return "❌ That " + name + " sign-in was not approved. Nothing was saved. Start again from Provider if you still want it."
	case strings.Contains(lower, "could not reach"), strings.Contains(lower, "connection"), strings.Contains(lower, "network"), strings.Contains(lower, "no such host"):
		return "❌ I could not reach " + name + " to finish that sign-in. Nothing was saved. Check the connection and try again from Provider."
	default:
		return "❌ That " + name + " sign-in did not work. Nothing was saved. Try again from Provider."
	}
}

// subscriptionStatusKeyboard is the action row for a provider status report.
// A signed-in provider offers switching and re-auth; a signed-out one only
// sign-in. signInLabel exists for Nous Portal, whose row names the portal
// rather than the provider. The status replies used to instruct the user to
// type /provider-login, which is a dead end for anyone driving the bot from
// its menus, so every row carries the button that does what the text asked.
func subscriptionStatusKeyboard(label, providerID, signInLabel string, signedIn bool) map[string]any {
	row := func(text, data string) map[string]string {
		return map[string]string{"text": text, "callback_data": data}
	}
	if signedIn {
		return map[string]any{"inline_keyboard": [][]map[string]string{
			{row("Switch to "+label, "provider:"+providerID), row("Sign in again", "provider:"+providerID+":relogin")},
		}}
	}
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{row("Sign in to "+signInLabel, "provider:"+providerID)},
	}}
}

// flowWatcher is one provider's terminal sign-in reporting: where to speak,
// what buttons to offer, and how to activate. The per-provider watch files
// keep only their login managers and these descriptors; the reporting below
// is the one copy.
type flowWatcher struct {
	// label is the display name used in reports. Buddy overrides it per
	// owner through productID, because CodeBuddy and WorkBuddy are separate
	// account systems with separate names.
	label string

	registry *flowRegistry[flowOwner]

	// notify posts an outcome to a chat. Each descriptor reaches through its
	// provider's notify var, so the test indirection on that var keeps
	// working unchanged.
	notify func(token string, chatID int64, text string, kb map[string]any)

	// keyboard builds the status action row.
	keyboard func(owner flowOwner, signedIn bool) map[string]any

	// activate switches the provider once the credential lands. flowID is the
	// registry key; the paste-shaped activations use it, buddy does not.
	activate func(token string, chatID int64, owner flowOwner, flowID string)

	// successText overrides the default completion sentence, which ends at
	// "stored and ready". The reporting appends the not-active reason either
	// way, because a report that hides why no switch happened strands the
	// reader.
	successText func(owner flowOwner) string

	// onFail handles a failure that deviates from the default report.
	// Returning true means handled; false falls through to the default.
	onFail func(token string, chatID int64, message string) bool
}

// displayName is the name reports use for this flow's provider.
func (w *flowWatcher) displayName(owner flowOwner) string {
	if owner.productID != "" {
		return owner.productID
	}
	return w.label
}

// track records the owner of a flow so its outcome can be reported.
func (w *flowWatcher) track(flowID string, chatID int64, activate bool, activeAtStart string) {
	w.registry.track(flowID, flowOwner{chatID: chatID, activate: activate, activeAtStart: activeAtStart})
}

// trackProduct is track with a buddy product id.
func (w *flowWatcher) trackProduct(flowID string, chatID int64, activate bool, activeAtStart, productID string) {
	w.registry.track(flowID, flowOwner{
		chatID: chatID, activate: activate, activeAtStart: activeAtStart, productID: productID,
	})
}

// deliverTerminal reports one terminal login state to the chat that owns it.
//
// statusText is the auth package's own name for the state, used only in the
// no-owner log line, where the difference between a flow that succeeded and
// one that failed with no one watching is the first thing an operator looks
// for. There is no cancel button on a login message: the approval expires on
// its own, and an unhandled cancel callback would be a dead button, which is
// worse than none.
func (w *flowWatcher) deliverTerminal(token, flowID, statusText string, outcome flowOutcome, message string) {
	owner, ok := w.registry.ownerOf(flowID)
	if !ok {
		// Started by something other than a chat button, or already reported.
		// Nothing to say to anyone in particular.
		line := w.label + " login " + flowID + " finished"
		if statusText != "" {
			line += " as " + statusText
		}
		logger.Info(line + " with no owning chat")
		return
	}
	w.registry.clear(flowID)
	switch outcome {
	case flowSucceeded:
		w.deliverSuccess(token, owner, flowID)
	case flowFailed:
		if w.onFail != nil && w.onFail(token, owner.chatID, message) {
			return
		}
		name := w.displayName(owner)
		if message != "" {
			logger.Warn(name + " sign-in failed: " + message)
		}
		w.notify(token, owner.chatID, signInFailureText(name, message), w.keyboard(owner, false))
	}
}

// deliverSuccess confirms a completed login and switches provider when that is
// what the chat asked for.
//
// The user is always told. Swapping the model answering underneath a
// conversation with nothing in the transcript to explain it is the surprising
// outcome, so a silent success is not an option even when it would be tidier.
func (w *flowWatcher) deliverSuccess(token string, owner flowOwner, flowID string) {
	name := w.displayName(owner)
	if flowActivationStillWanted(name, owner.activate, owner.activeAtStart) {
		// The activate path sends its own confirmation naming the model, so
		// posting another here would be a duplicate.
		w.activate(token, owner.chatID, owner, flowID)
		return
	}
	text := "✅ Signed in to " + name + ". It is ready to use."
	if w.successText != nil {
		text = w.successText(owner)
	}
	// The keyboard is built for a signed-in provider: the credential exists at
	// this point, so offering only "Sign in to X" would repeat what just
	// happened instead of offering what is now possible.
	w.notify(token, owner.chatID, text+"\n\n"+flowNotActiveReason(name, owner.activate), w.keyboard(owner, true))
}
