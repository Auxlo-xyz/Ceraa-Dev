package telegram

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ceraa/harness/question"
)

// Telegram rejects a whole message whose inline_keyboard carries callback_data
// longer than 64 bytes: not the offending button, the message. So an over-long
// button does not degrade, it deletes the menu.
//
// Two menus were over the limit and both failed in production. The permission
// buttons inlined a provider call id, already 41 bytes, plus a decision and a tool
// name: 71 to 78 bytes. The question buttons inlined the same call id plus the
// answer text, which is model prose: 109 bytes for one ordinary sentence. A
// permission prompt that cannot be displayed is worse than no prompt, because the
// tool then blocks for its full five minute timeout, retries, and the run looks
// like a stalled model.
//
// So nothing unbounded goes in callback_data. Each pending request gets a short
// random token, and the token carries a fixed-width reference to state held here.
// The request id, the tool name and the answer text stay on this side.

// callbackTokenBytes is 8, so a token is 16 hex characters. Comfortably inside the
// limit even with a prefix and a decision code, and short enough to stay readable
// in a callback log.
const callbackTokenBytes = 8

// pendingCallback is what a token stands for.
type pendingCallback struct {
	SessionID string
	RequestID string
	// ChatID and UserID bind the token to the chat it was issued in and
	// the one user who may answer it. A token is a bearer string inside
	// callback_data; without the binding, the same button rendered or
	// replayed in another chat, or tapped by another user who can reach
	// the chat, would answer a run it was never issued for. SessionID
	// binds it to the asking run's session.
	ChatID int64
	UserID int64
	Tool   string
	// Scope is the actor+chat allow-always scope this request belongs to.
	Scope string
	// ReceiptID is the approval receipt this prompt settles, named in
	// the decision message so the chat carries the reference.
	ReceiptID string
	// Answer is the text a question button submits. Empty for a permission, which
	// carries its decision in the callback data instead.
	Answer string
	// Prefix, Header and Question are the question card itself, carried so
	// the answered and typing states re-render the same card with one line
	// changed instead of replacing it with an orphan outcome.
	Prefix   string
	Header   string
	Question string
}

var (
	callbackTokenMu sync.Mutex
	callbackTokens  = map[string]pendingCallback{}
	// callbackTokenSeen stores each token's expiry rather than its lit time, because
	// one token does not have one lifetime: a permission button is stale after
	// ten minutes, while a question button has to outlive the hour-long question
	// it belongs to.
	callbackTokenSeen = make(map[string]time.Time)
)

// callbackTokenTTL is the lifetime of a token the caller does not specifically
// bound: the permission prompt, whose answer window is five minutes anyway.
// Question tokens mint with a longer one from questionKeyboard.
const callbackTokenTTL = 10 * time.Minute

// newCallbackToken mints a token and returns it alongside the id it is stored
// under, so the caller has only one value to thread through.
func newCallbackToken(p pendingCallback) string {
	return newCallbackTokenWithTTL(p, callbackTokenTTL)
}

// newCallbackTokenWithTTL mints a token that lives for ttl. The caller picks the
// lifetime because the map sweep is the only thing that retires a token, and a
// question's buttons must survive at least as long as the question does.
func newCallbackTokenWithTTL(p pendingCallback, ttl time.Duration) string {
	buf := make([]byte, callbackTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is not a condition to ship a colliding token.
		panic("ceraa: crypto/rand unavailable: " + err.Error())
	}
	id := hex.EncodeToString(buf)
	callbackTokenMu.Lock()
	defer callbackTokenMu.Unlock()
	sweepCallbackTokensLocked(time.Now())
	callbackTokens[id] = p
	callbackTokenSeen[id] = time.Now().Add(ttl)
	return id
}

// takeCallbackToken resolves a token, consuming it. One tap, one answer: leaving
// it in the map would let a second tap on an old message answer a new request.
func takeCallbackToken(id string) (pendingCallback, bool) {
	callbackTokenMu.Lock()
	defer callbackTokenMu.Unlock()
	p, ok := callbackTokens[id]
	if !ok {
		return pendingCallback{}, false
	}
	delete(callbackTokens, id)
	delete(callbackTokenSeen, id)
	return p, true
}

// peekCallbackToken resolves without consuming, for the permission path where the
// decision code is carried alongside the token and the same token legitimately
// arrives once per button rather than once per answer.
func peekCallbackToken(id string) (pendingCallback, bool) {
	callbackTokenMu.Lock()
	defer callbackTokenMu.Unlock()
	p, ok := callbackTokens[id]
	return p, ok
}

// callbackBoundTo reports whether a tap comes from the chat and user the
// token was issued to. A zero UserID is a legacy or owner-unknown mint and
// matches on chat alone; the chat must always match.
func (p pendingCallback) callbackBoundTo(chatID, userID int64) bool {
	if p.ChatID != 0 && p.ChatID != chatID {
		return false
	}
	return p.UserID == 0 || p.UserID == userID
}

func dropCallbackToken(id string) {
	callbackTokenMu.Lock()
	defer callbackTokenMu.Unlock()
	delete(callbackTokens, id)
	delete(callbackTokenSeen, id)
}

// sweepCallbackTokensLocked drops expired entries, visiting a bounded number per
// call so a burst of renders cannot turn into a long pause.
func sweepCallbackTokens(now time.Time) {
	callbackTokenMu.Lock()
	defer callbackTokenMu.Unlock()
	sweepCallbackTokensLocked(now)
}

func sweepCallbackTokensLocked(now time.Time) {
	checked := 0
	for id, expires := range callbackTokenSeen {
		if now.After(expires) {
			delete(callbackTokens, id)
			delete(callbackTokenSeen, id)
		}
		checked++
		if checked >= 64 {
			return
		}
	}
}

// permissionKeyboard builds the permission prompt's keyboard.
//
// One token, three buttons. The request id, the tool name and the decision words
// used to be inlined here, which put callback_data at 71 to 78 bytes against a 64
// byte limit, and Telegram rejects the whole message rather than the one button.
// The prompt then never appeared, and the tool sat on its five minute timeout
// with nothing on screen to answer it — which reads as a stalled model.
func permissionKeyboard(p pendingCallback) map[string]any {
	ref := newCallbackToken(p)
	return map[string]any{"inline_keyboard": [][]map[string]string{{
		{"text": "✓ Allow once", "callback_data": "perm:" + ref + ":a"},
		{"text": "✓ Always allow this", "callback_data": "perm:" + ref + ":s"},
		{"text": "✕ Deny", "callback_data": "perm:" + ref + ":d"},
	}}}
}

// questionKeyboard builds a question's keyboard: the widget half of the
// card. Short options pair two to a row, long ones take the full width,
// and "Type an answer" closes the card on its own row. There is no Close
// button: closing hid the card while the question stayed pending for its
// hour, which read as answered when nothing was.
//
// A token per option, so the answer text never enters callback_data. It used to be
// inlined whole: one ordinary sentence put the data at 109 bytes, so a question
// with real options in it was rejected outright and could not be rendered at all.
//
// Every token here outlives the question itself: the manager waits an hour
// (question.DefaultTimeout), so a button that dies at the generic ten-minute
// sweep answers taps with "expired" while the card is still the live question.
func questionKeyboard(p pendingCallback, options []string, freeForm bool) map[string]any {
	var rows [][]map[string]string
	newQuestionToken := func(p pendingCallback) string {
		return newCallbackTokenWithTTL(p, question.DefaultTimeout+5*time.Minute)
	}
	// Trim, drop empties and duplicates: the model occasionally offers the
	// same answer twice, and two identical buttons is clutter, not choice.
	seen := map[string]bool{}
	var opts []string
	for _, opt := range options {
		opt = strings.TrimSpace(opt)
		if opt == "" || seen[opt] {
			continue
		}
		seen[opt] = true
		opts = append(opts, opt)
	}
	button := func(opt string) map[string]string {
		ref := newQuestionToken(pendingCallback{SessionID: p.SessionID, RequestID: p.RequestID, ChatID: p.ChatID, UserID: p.UserID, Answer: opt, Prefix: p.Prefix, Header: p.Header, Question: p.Question})
		return map[string]string{"text": questionButtonLabel(opt), "callback_data": "qans:" + ref}
	}
	for i := 0; i < len(opts); {
		// Pair only when both labels sit comfortably side by side on a
		// phone; a long option squeezed into half a row truncates into
		// meaninglessness, so it takes the row alone.
		if i+1 < len(opts) && utf8.RuneCountInString(opts[i]) <= 20 && utf8.RuneCountInString(opts[i+1]) <= 20 {
			rows = append(rows, []map[string]string{button(opts[i]), button(opts[i+1])})
			i += 2
			continue
		}
		rows = append(rows, []map[string]string{button(opts[i])})
		i++
	}
	// The type-an-answer row is unconditional. Without a way to type, the user
	// is limited to the exact strings offered, which is wrong whenever the
	// answer is a value, a path, or a name, and offering options never means
	// the answer must be one of them. freeForm still matters to the renderer:
	// it marks the next plain message as an answer up front, while here the
	// user opts into typing by tapping first.
	typeRef := newQuestionToken(pendingCallback{SessionID: p.SessionID, RequestID: p.RequestID, ChatID: p.ChatID, UserID: p.UserID, Prefix: p.Prefix, Header: p.Header, Question: p.Question})
	rows = append(rows, []map[string]string{{"text": "✎ Type an answer", "callback_data": "qtype:" + typeRef}})
	return map[string]any{"inline_keyboard": rows}
}

// questionButtonLabel caps a button label so one long option cannot stretch
// the card; the full answer text rides behind the token untouched.
func questionButtonLabel(opt string) string {
	const maxRunes = 48
	if utf8.RuneCountInString(opt) <= maxRunes {
		return opt
	}
	return string([]rune(opt)[:maxRunes-1]) + "…"
}
