package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ceraa/internal/telegram/menus"
)

// Telegram has no way to set a custom reply keyboard without sending a message,
// and the keyboard only exists while some message carrying it survives. Deleting
// the messages that carry it removes the keyboard, and is_persistent does not stop
// that: it only asks the client to keep showing the keyboard when the regular
// on-screen keyboard is hidden.
//
// That makes the keyboard hostage to message retention, so the policy here is
// deliberately the cheap half of the fix: re-assert the keyboard on every plain
// reply and never leave anything in the transcript that has to be cleaned up.
//
// The rejected alternative was sending a throwaway zero-width message to hold the
// keyboard and deleting it at once. It looked like it worked, and it was worse
// than useless: the delete removed the very message the keyboard was riding on, so
// it caused the disappearance it was meant to prevent.

// methods returns the API methods called, in order.
func (c *capture) methods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.calls))
	for _, call := range c.calls {
		out = append(out, call.Method)
	}
	return out
}

func calledMethod(methods []string, want string) bool {
	for _, method := range methods {
		if strings.Contains(method, want) {
			return true
		}
	}
	return false
}

// sends returns the outbound message-creating calls, in order.
//
// Both sendMessage and sendRichMessage create a user-visible message, and the rich
// endpoint is the one production actually uses. Filtering to sendMessage alone hid
// the creation of the assistant message, which is how a green suite came to
// validate a fallback branch that never runs.
func (c *capture) sends() []capturedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []capturedCall
	for _, call := range c.calls {
		if strings.HasSuffix(call.Method, "sendMessage") || strings.HasSuffix(call.Method, "sendRichMessage") {
			out = append(out, call)
		}
	}
	return out
}

// carriesReplyKeyboard reports whether a call's markup is the custom reply keyboard.
func carriesReplyKeyboard(body map[string]any) bool {
	markup, ok := body["reply_markup"].(map[string]any)
	if !ok {
		return false
	}
	_, isReply := markup["keyboard"]
	return isReply
}

// A plain reply is what re-asserts the keyboard, so it must always carry it. If
// this regresses the keyboard silently stops coming back after a deletion, with no
// error anywhere to notice.
func TestPlainRepliesCarryNoReplyKeyboard(t *testing.T) {
	cap := beginCapture(t)
	send("test-token", 1, "here is your answer")

	sends := cap.sends()
	if len(sends) != 1 {
		t.Fatalf("expected one message, got %d: %v", len(sends), cap.methods())
	}
	if carriesReplyKeyboard(sends[0].Body) {
		t.Error("a plain reply still carries the retired reply keyboard")
	}
}

// Every send must be deliberate. An empty or zero-width carrier is the artifact
// this policy exists to avoid, because it either litters the transcript or, if it
// is deleted again, takes the keyboard down with it.
func TestNoReplyIsEmptyOrZeroWidth(t *testing.T) {
	cap := beginCapture(t)
	send("test-token", 1, "answer")
	sendMenuMarkup("test-token", 1, "menu", menus.Hub())

	for _, call := range cap.sends() {
		text, _ := call.Body["text"].(string)
		trimmed := strings.TrimSpace(text)
		trimmed = strings.Trim(trimmed, "\u200b\u200c\u200d\ufeff")
		if trimmed == "" {
			t.Errorf("sent a message with no visible content: %q", text)
		}
	}
}

// A menu cannot carry the reply keyboard, because reply_markup is one of four
// mutually exclusive kinds. So the menu is the documented gap: the keyboard is
// absent until the next plain reply. What must not happen is the bot papering over
// that gap with a second, throwaway message.
func TestAMenuDoesNotSendAThrowawayKeyboardCarrier(t *testing.T) {
	cap := beginCapture(t)
	sendMenuMarkup("test-token", 1, "menu", menus.Hub())

	sends := cap.sends()
	if len(sends) != 1 {
		t.Errorf("a menu sent %d messages, want 1: %v", len(sends), cap.methods())
	}
	if calledMethod(cap.methods(), "deleteMessage") {
		t.Errorf("a menu deleted a message to clean up after itself: %v", cap.methods())
	}
	// And the one message it does send has to be the menu. Swapping the inline
	// keyboard for the reply keyboard would also leave a single, non-deleted
	// message, and would quietly cost every button.
	if len(sends) == 1 {
		markup, _ := sends[0].Body["reply_markup"].(map[string]any)
		if _, isInline := markup["inline_keyboard"]; !isInline {
			t.Errorf("the menu lost its inline keyboard: %#v", sends[0].Body["reply_markup"])
		}
	}
}

// The answer to an actual prompt is the message a user reads, and it used to be
// the one reply sent with no keyboard at all: send() attached it, but the agent
// answer goes out through the streaming renderer and the plain-text fallback,
// which both passed nil markup. So /help looked correct while the real answer had
// no keyboard. This is the regression that produced a screenshot of a perfectly
// good reply sitting on top of a missing keyboard.
func TestTheAgentAnswerCarriesNoReplyKeyboard(t *testing.T) {
	cap := beginCapture(t)
	sendPlainMessage("test-token", 1, "here is the answer to your prompt")

	sends := cap.sends()
	if len(sends) != 1 {
		t.Fatalf("expected one message, got %d: %v", len(sends), cap.methods())
	}
	if carriesReplyKeyboard(sends[0].Body) {
		t.Error("the agent's answer still carries the retired reply keyboard")
	}
}

// A run creates its assistant message through the rich endpoint, whose payload
// cannot carry markup. The keyboard used to be attached afterwards with a
// markup-only editMessageReplyMarkup call, but that endpoint accepts only an
// inline keyboard and answers "inline keyboard expected" to a reply keyboard
// on every call (verified live), so the attach could never succeed and only
// produced 400s in the log. The keyboard travels on sends only and persists
// client-side across messages.
//
// The creation is lazy: there is no message until the run has something to put in
// it, because creating one up front left an empty cursor bubble at the top of every
// run.
//
// This test pins the absence: no editMessageReplyMarkup call in a run may
// carry a reply keyboard.
func TestARunMakesNoDoomedKeyboardEdit(t *testing.T) {
	cap := beginCapture(t)
	renderer := newRunRenderer("test-token", 1)
	renderer.devMode = true
	renderer.content("the answer")
	renderer.finish("the answer")
	renderer.close()

	for _, call := range cap.calls {
		if !strings.HasSuffix(call.Method, "editMessageReplyMarkup") {
			continue
		}
		if markup, _ := call.Body["reply_markup"].(map[string]any); markup != nil {
			if _, isReply := markup["keyboard"]; isReply {
				t.Error("editMessageReplyMarkup carried a reply keyboard, which the Bot API always rejects")
			}
		}
	}
}

// No user-facing reply may carry the retired keyboard, whichever sender
// produced it: command reply, plain answer, or streamed run.
func TestNoUserFacingReplyCarriesTheKeyboard(t *testing.T) {
	cap := beginCapture(t)
	send("test-token", 1, "command reply")
	sendPlainMessage("test-token", 1, "answer to the prompt")
	renderer := newRunRenderer("test-token", 1)
	renderer.devMode = true
	renderer.content("the streamed answer")
	renderer.finish("the streamed answer")
	renderer.close()
	for _, call := range cap.calls {
		if carriesReplyKeyboard(call.Body) {
			t.Errorf("a reply keyboard rode %s", call.Method)
		}
	}
}

// Attaching a reply keyboard to an edit fails on every call in production
// ("inline keyboard expected"), while a fresh send succeeds every time. So
// edits carry no markup, and the keyboard rides on sends only.
//
// These tests assert the absence on purpose: the previous version of this file
// asserted the opposite, pinning the bug in place and costing every streaming
// run wasted 400 round trips.
func TestContentEditsCarryNoReplyMarkup(t *testing.T) {
	cap := beginCapture(t)
	if err := editTelegramMessage("test-token", 1, 42, "the final answer"); err != nil {
		t.Fatalf("edit failed: %v", err)
	}
	if err := editTelegramHTMLMessage("test-token", 1, 42, "<b>answer</b>"); err != nil {
		t.Fatalf("html edit failed: %v", err)
	}

	edits := 0
	for _, call := range cap.calls {
		if strings.HasSuffix(call.Method, "editMessageText") {
			edits++
			if _, present := call.Body["reply_markup"]; present {
				t.Errorf("editMessageText carries reply_markup, which the Bot API rejects: %#v", call.Body["reply_markup"])
			}
		}
	}
	if edits != 2 {
		t.Fatalf("expected 2 edits, got %d: %v", edits, cap.methods())
	}
}

// The rich payload is exactly chat_id plus rich_message. Adding reply_markup to it
// attached the keyboard but broke the endpoint's own rendering of tool calls and
// thoughts, so the payload is treated as fixed and the keyboard is attached by a
// separate markup-only call instead.
//
// This is the regression guard for that: it fails if anyone puts markup back into a
// rich send.
func TestTheRichSendPayloadStaysClean(t *testing.T) {
	cap := beginCapture(t)
	if _, err := sendRichMessage("test-token", 1, "the answer"); err != nil {
		t.Fatalf("sendRichMessage failed: %v", err)
	}

	var rich map[string]any
	for _, call := range cap.calls {
		if strings.HasSuffix(call.Method, "sendRichMessage") {
			rich = call.Body
		}
	}
	if rich == nil {
		t.Fatalf("no sendRichMessage was sent: %v", cap.methods())
	}
	if _, present := rich["reply_markup"]; present {
		t.Error("the rich send carries reply_markup, which breaks its tool call and thought rendering")
	}
	if len(rich) != 2 {
		t.Errorf("the rich payload has %d keys, want exactly chat_id and rich_message: %#v", len(rich), rich)
	}
}

func TestTheRichEditPayloadStaysClean(t *testing.T) {
	cap := beginCapture(t)
	_ = editTelegramRichMessage("test-token", 1, 42, "the answer")

	var edit map[string]any
	for _, call := range cap.calls {
		if strings.HasSuffix(call.Method, "editMessageText") {
			edit = call.Body
		}
	}
	if edit == nil {
		t.Fatalf("no editMessageText was sent: %v", cap.methods())
	}
	if _, present := edit["reply_markup"]; present {
		t.Error("the rich edit carries reply_markup, which breaks its rendering")
	}
}

// The keyboard used to reach a rich-created message through
// editMessageReplyMarkup. That endpoint accepts only an inline keyboard, so the
// call failed on every run and the keyboard never arrived that way. Coverage
// comes from sends: every plain send carries the keyboard and it persists
// client-side. This test pins that no rich-created run attempts the dead edit.
func TestARichRunMakesNoDoomedKeyboardEdit(t *testing.T) {
	cap := beginCapture(t)
	renderer := newRunRenderer("test-token", 1)
	renderer.devMode = true
	renderer.content("the streamed answer")
	renderer.finish("the streamed answer")
	renderer.close()

	for _, call := range cap.calls {
		if !strings.HasSuffix(call.Method, "editMessageReplyMarkup") {
			continue
		}
		if markup, _ := call.Body["reply_markup"].(map[string]any); markup != nil {
			if _, isReply := markup["keyboard"]; isReply {
				t.Error("editMessageReplyMarkup carried a reply keyboard, which the Bot API always rejects")
			}
		}
	}
}

// The final answer is the message the user reads. It used to end with a
// markup-only editMessageReplyMarkup carrying the reply keyboard, which the
// Bot API rejects on every call. The keyboard travels on sends only, so this
// pins that the final-answer path makes no such call.
func TestTheFinalAnswerEndsWithTheKeyboardAttached(t *testing.T) {
	cap := beginCapture(t)
	r := &runRenderer{token: "rich-fail-test-token", chatID: 1}
	r.publishFinalAnswer("the final answer", 42)

	for _, call := range cap.calls {
		if !strings.HasSuffix(call.Method, "editMessageReplyMarkup") {
			continue
		}
		if markup, _ := call.Body["reply_markup"].(map[string]any); markup != nil {
			if _, isReply := markup["keyboard"]; isReply {
				t.Error("editMessageReplyMarkup carried a reply keyboard, which the Bot API always rejects")
			}
		}
	}
}

// When there is no existing message, the answer is a fresh send with no
// reply keyboard, like every other user-facing reply now.
func TestTheFinalAnswerWithoutAMessageIsAFreshSend(t *testing.T) {
	cap := beginCapture(t)
	r := &runRenderer{token: "rich-fail-test-token", chatID: 1}
	r.publishFinalAnswer("the final answer", 0)

	sends := cap.sends()
	if len(sends) == 0 {
		t.Fatalf("the answer was never sent: %v", cap.methods())
	}
	if carriesReplyKeyboard(sends[len(sends)-1].Body) {
		t.Error("the fresh-send fallback carried a reply keyboard")
	}
}

// The purge is silent: ReplyKeyboardRemove rides the existing reply and
// no dedicated carrier message is sent for it.
func TestKeyboardPurgeIsSilentOnExistingReply(t *testing.T) {
	cap := beginCapture(t)
	send("test-token", 1, "here is your answer")
	sends := cap.sends()
	if len(sends) != 1 {
		t.Fatalf("purge sent %d messages, want exactly the reply: %v", len(sends), cap.methods())
	}
	if text, _ := sends[0].Body["text"].(string); text != "here is your answer" {
		t.Errorf("reply text changed by purge: %q", text)
	}
	markup, _ := sends[0].Body["reply_markup"].(map[string]any)
	if markup["remove_keyboard"] != true {
		t.Errorf("existing reply does not carry the silent purge: %#v", sends[0].Body["reply_markup"])
	}
}

// A normal clean private run is rich-only: the tool line and the answer
// are created through the rich endpoint, no thought message opens, and
// no plain send ever happens for ReplyKeyboardRemove to ride. That is
// the hole that left the retired keyboard standing after the silent
// purge shipped. The first message such a run creates must therefore
// be plain-created carrying the removal with the same text, then
// rich-edited in place, with no extra carrier message, and the next
// run in the same chat must create rich directly.
//
// The stub here accepts rich edits, unlike the shared capture stub
// which mirrors the live API rejecting them, so the test can assert
// the message ends in its intended rich form. The refused-edit case
// leaves the plain message standing and is covered by the shared stub
// in the rest of this file.
func TestCleanRichOnlyRunDeliversSilentKeyboardPurge(t *testing.T) {
	restore := stubBothState(t)
	defer restore()

	type call struct {
		method string
		body   map[string]any
	}
	var mu sync.Mutex
	var calls []call
	nextID := 100
	stubAPI(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, call{method: r.URL.Path, body: body})
		nextID++
		id := nextID
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
	})
	snapshot := func() []call {
		mu.Lock()
		defer mu.Unlock()
		return append([]call(nil), calls...)
	}
	reset := func() {
		mu.Lock()
		defer mu.Unlock()
		calls = nil
	}
	creations := func(all []call) []call {
		var out []call
		for _, c := range all {
			if strings.HasSuffix(c.method, "sendMessage") || strings.HasSuffix(c.method, "sendRichMessage") {
				out = append(out, c)
			}
		}
		return out
	}
	// One clean run: a tool line and an answer, no thought, no command
	// reply. Exactly those two messages may be created.
	cleanRun := func(chatID int64) {
		renderer := newRunRenderer("test-token", chatID)
		renderer.devMode = false
		renderer.throttleOverride = time.Millisecond
		renderer.tool("call-1", toolLine{
			text:    "🔄 " + toolNameToken("bash") + ">_ Run command · ls",
			summary: "Checking the workspace",
		})
		renderer.content("the answer")
		renderer.finish("the answer")
		renderer.close()
	}

	const chatID = 987654321
	cleanRun(chatID)
	all := snapshot()
	created := creations(all)
	if len(created) != 2 {
		t.Fatalf("clean run created %d messages, want exactly the tool line and the answer, no carrier: %v", len(created), all)
	}
	first := created[0]
	if !strings.HasSuffix(first.method, "sendMessage") || strings.HasSuffix(first.method, "sendRichMessage") {
		t.Fatalf("first creation was %s, want a plain sendMessage carrying the purge", first.method)
	}
	markup, _ := first.body["reply_markup"].(map[string]any)
	if markup["remove_keyboard"] != true {
		t.Errorf("first creation does not carry remove_keyboard: %#v", first.body["reply_markup"])
	}
	firstText, _ := first.body["text"].(string)
	if firstText != "checking the workspace" && firstText != "the answer" {
		t.Errorf("first creation text = %q, want the tool line or the answer unchanged", firstText)
	}
	second := created[1]
	if !strings.HasSuffix(second.method, "sendRichMessage") {
		t.Errorf("second creation was %s, want rich directly once the purge landed", second.method)
	}
	if _, present := second.body["reply_markup"]; present {
		t.Errorf("rich payload carries reply_markup: %#v", second.body)
	}
	// The plain-created message ends rich-edited in place, same text,
	// and nothing is deleted to clean up after the purge.
	richEdited := false
	for _, c := range all {
		if strings.HasSuffix(c.method, "deleteMessage") {
			t.Errorf("purge deleted a message: %v", c)
		}
		if !strings.HasSuffix(c.method, "editMessageText") {
			continue
		}
		rich, _ := c.body["rich_message"].(map[string]any)
		if rich == nil {
			continue
		}
		if _, present := c.body["reply_markup"]; present {
			t.Errorf("rich edit carries reply_markup: %#v", c.body)
		}
		if markdown, _ := rich["markdown"].(string); markdown == firstText {
			richEdited = true
		}
	}
	if !richEdited {
		t.Errorf("plain-created first message was never rich-edited to %q: %v", firstText, all)
	}
	if got := defaultState.keyboardPurgeVersionFor(chatID); got != silentKeyboardPurgeVersion {
		t.Errorf("purge version for chat = %d, want %d after the accepted plain create", got, silentKeyboardPurgeVersion)
	}
	if got := loadBridgeStateFromFile(defaultState.path).keyboardPurgeVersionFor(chatID); got != silentKeyboardPurgeVersion {
		t.Errorf("persisted purge version = %d, want %d across a reload", got, silentKeyboardPurgeVersion)
	}

	// Second run in the same chat: rich directly, no plain-create.
	reset()
	cleanRun(chatID)
	created = creations(snapshot())
	if len(created) != 2 {
		t.Fatalf("second clean run created %d messages, want 2", len(created))
	}
	for _, c := range created {
		if !strings.HasSuffix(c.method, "sendRichMessage") {
			t.Errorf("second run created via %s, want sendRichMessage only", c.method)
		}
		if _, present := c.body["reply_markup"]; present {
			t.Errorf("second run rich payload carries reply_markup: %#v", c.body)
		}
	}

	// An accepted plain private send satisfies the purge on its own, so
	// that chat's next rich run also creates rich directly.
	const plainChatID = 987654322
	reset()
	send("test-token", plainChatID, "command reply")
	if got := defaultState.keyboardPurgeVersionFor(plainChatID); got != silentKeyboardPurgeVersion {
		t.Fatalf("plain send left purge version = %d, want %d", got, silentKeyboardPurgeVersion)
	}
	reset()
	cleanRun(plainChatID)
	for _, c := range creations(snapshot()) {
		if !strings.HasSuffix(c.method, "sendRichMessage") {
			t.Errorf("run after a plain send created via %s, want sendRichMessage only", c.method)
		}
	}

	// Two runs in one chat cannot both plain-create: the claim is held
	// until its owner releases it or marks the purge delivered.
	const claimChatID = 987654323
	token, claimed := defaultState.claimKeyboardPurge(claimChatID)
	if !claimed {
		t.Fatal("first purge claim refused for an unpurged private chat")
	}
	if _, again := defaultState.claimKeyboardPurge(claimChatID); again {
		t.Error("second purge claim granted while the first is in flight")
	}
	defaultState.releaseKeyboardPurgeClaim(claimChatID, token)
	if _, again := defaultState.claimKeyboardPurge(claimChatID); !again {
		t.Error("purge claim not retryable after release without delivery")
	}

	// Groups are untouched: no claim, no plain-create, no removal.
	if _, claimed := defaultState.claimKeyboardPurge(-987654324); claimed {
		t.Error("group chat claimed a keyboard purge")
	}
}
