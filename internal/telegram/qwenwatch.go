package telegram

import (
	"context"
	"sync"

	"ceraa/internal/logger"
	"ceraa/internal/qwenauth"
)

// The Qwen device login finishes on its own: the user approves in the
// browser while the poll runs in the background, and the completion switches
// provider without another tap. Without the report the credential would arrive
// silently and the next message would run on whatever was selected before.

// qwenFlowOwner records which chat started a login and what it wanted.
type qwenFlowOwner struct {
	chatID        int64
	activate      bool
	activeAtStart string
}

var qwenFlows sync.Map

// trackQwenFlow records the owner of a flow so its outcome can be reported.
func trackQwenFlow(flowID string, chatID int64, activate bool, activeAtStart string) {
	if flowID == "" {
		return
	}
	qwenFlows.Store(flowID, qwenFlowOwner{
		chatID: chatID, activate: activate, activeAtStart: activeAtStart,
	})
}

func qwenFlowOwnerOf(flowID string) (qwenFlowOwner, bool) {
	value, ok := qwenFlows.Load(flowID)
	if !ok {
		return qwenFlowOwner{}, false
	}
	owner, ok := value.(qwenFlowOwner)
	return owner, ok
}

func clearQwenFlow(flowID string) { qwenFlows.Delete(flowID) }

// qwenBeginLogin mints a login flow without touching the network: Start only
// builds the approval URL locally. Split out so tests can stub the manager
// without reaching the live service.
var qwenBeginLogin = func() (*qwenauth.Manager, *qwenauth.Flow, error) {
	mgr := qwenauth.NewManager()
	flow, err := mgr.Start()
	if err != nil {
		return nil, nil, err
	}
	return mgr, flow, nil
}

// qwenPollLogin blocks until approval, expiry or failure. Split out so tests
// can settle a flow without polling the live service for five minutes.
var qwenPollLogin = func(mgr *qwenauth.Manager, flow *qwenauth.Flow) error {
	return mgr.Poll(context.Background(), flow)
}

// deliverQwenTerminal reports one terminal login state to the chat that owns
// it. There is no cancel button on the login message: the approval expires in
// five minutes on its own, and an unhandled cancel callback would be a dead
// button, which is worse than none.
func deliverQwenTerminal(token string, flowID string, succeeded bool, message string) {
	owner, ok := qwenFlowOwnerOf(flowID)
	if !ok {
		logger.Info("Qwen login " + flowID + " finished with no owning chat")
		return
	}
	clearQwenFlow(flowID)
	if !succeeded {
		qwenNotify(token, owner.chatID, "❌ Qwen sign-in did not complete."+qwenFailureDetail(message), qwenStatusKeyboard(false))
		return
	}
	if flowActivationStillWanted("Qwen", owner.activate, owner.activeAtStart) {
		activateQwenProvider(token, owner.chatID)
		return
	}
	qwenNotify(token, owner.chatID,
		"✅ Qwen sign-in completed. The credential is stored and ready.\n\n"+
			flowNotActiveReason("Qwen", owner.activate),
		qwenStatusKeyboard(false))
}

func qwenFailureDetail(message string) string {
	if message == "" {
		return ""
	}
	return "\n\n" + message
}

// qwenNotify posts a Qwen outcome to a chat. Indirected so a test can observe
// that the user was actually told, which is the requirement rather than only
// that some internal flag flipped.
var qwenNotify = func(token string, chatID int64, text string, kb map[string]any) {
	sendHTML(token, chatID, text, kb)
}

// qwenStatusKeyboard is the action row for a Qwen status report.
func qwenStatusKeyboard(signedIn bool) map[string]any {
	row := func(text, data string) map[string]string {
		return map[string]string{"text": text, "callback_data": data}
	}
	if signedIn {
		return map[string]any{"inline_keyboard": [][]map[string]string{
			{row("Switch to Qwen", "provider:qwen"), row("Sign in again", "provider:qwen:relogin")},
		}}
	}
	return map[string]any{"inline_keyboard": [][]map[string]string{
		{row("Sign in to Qwen", "provider:qwen")},
	}}
}
