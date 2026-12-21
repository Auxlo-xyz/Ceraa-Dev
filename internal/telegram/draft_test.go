package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// draftTelegram records every Bot API call and can refuse the draft
// endpoints, so the fallback ladder is exercised against the same shapes
// production returns: drafts answer result true, sends answer a message.
type draftTelegram struct {
	mu           sync.Mutex
	calls        []draftCall
	failRich     bool
	failPlain    bool
	failSendRich bool
	nextID       int
	// delayRich, when set, blocks rich draft responses until it is
	// closed, so a test can hold a draft send in flight across a
	// block boundary.
	delayRich chan struct{}
	// richStarted is closed when the first rich draft arrives.
	richStarted chan struct{}
}

type draftCall struct {
	method string
	body   map[string]any
}

func (d *draftTelegram) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		d.mu.Lock()
		d.calls = append(d.calls, draftCall{method: method, body: body})
		fail := (method == "sendRichMessageDraft" && d.failRich) ||
			(method == "sendMessageDraft" && d.failPlain) ||
			((method == "sendRichMessage" || method == "sendMessage") && d.failSendRich)
		d.nextID++
		id := 900 + d.nextID
		delay := d.delayRich
		started := d.richStarted
		d.mu.Unlock()
		if method == "sendRichMessageDraft" && started != nil {
			select {
			case <-started:
			default:
				close(started)
			}
		}
		if method == "sendRichMessageDraft" && delay != nil {
			<-delay
		}
		if fail {
			b, _ := json.Marshal(map[string]any{"ok": false, "error_code": 400, "description": "draft is unavailable"})
			_, _ = w.Write(b)
			return
		}
		if strings.HasSuffix(method, "Draft") {
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})
		_, _ = w.Write(b)
	}))
}

func (d *draftTelegram) methods() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.calls))
	for _, call := range d.calls {
		out = append(out, call.method)
	}
	return out
}

func (d *draftTelegram) callsFor(method string) []draftCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []draftCall
	for _, call := range d.calls {
		if call.method == method {
			out = append(out, call)
		}
	}
	return out
}

func waitForCalls(t *testing.T, fake *draftTelegram, method string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(fake.callsFor(method)) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("calls %v never reached %d x %s", fake.methods(), want, method)
}

func newDraftRenderer(t *testing.T, fake *draftTelegram, chatID int64) *runRenderer {
	t.Helper()
	t.Setenv("CERAA_DRAFT_STREAMING", "on")
	srv := fake.server(t)
	t.Cleanup(srv.Close)
	old := telegramAPIBase
	telegramAPIBase = srv.URL + "/bot"
	t.Cleanup(func() { telegramAPIBase = old })
	r := newRunRenderer("token", chatID)
	r.throttleOverride = time.Millisecond
	t.Cleanup(r.close)
	return r
}

func TestRichDraftStreamsWithStopButtonAndFinalPersists(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 42)
	if !r.draftEnabled {
		t.Fatal("private chat renderer should stream drafts")
	}
	// The draft opens immediately as the empty Thinking placeholder.
	waitForCalls(t, fake, "sendMessageDraft", 1)
	placeholder := fake.callsFor("sendMessageDraft")[0]
	if placeholder.body["text"] != "" || placeholder.body["can_stop"] != true {
		t.Fatalf("placeholder body = %v, want empty text with stop button", placeholder.body)
	}
	r.content("Hello")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	r.content(" world")
	waitForCalls(t, fake, "sendRichMessageDraft", 2)

	drafts := fake.callsFor("sendRichMessageDraft")
	if len(drafts) != 2 {
		t.Fatalf("rich drafts = %d, want 2 (calls %v)", len(drafts), fake.methods())
	}
	firstID, _ := drafts[0].body["draft_id"].(float64)
	secondID, _ := drafts[1].body["draft_id"].(float64)
	if firstID == 0 || firstID != secondID {
		t.Fatalf("draft ids %v then %v, want one non-zero id per reply", firstID, secondID)
	}
	if placeholder.body["draft_id"] != drafts[0].body["draft_id"] {
		t.Fatalf("placeholder id %v != prose id %v, want one id per reply", placeholder.body["draft_id"], drafts[0].body["draft_id"])
	}
	for _, draft := range drafts {
		if draft.body["can_stop"] != true || draft.body["keep_on_stop"] != true {
			t.Fatalf("draft missing stop flags: %v", draft.body)
		}
	}
	if got := fake.callsFor("sendRichMessage"); len(got) != 0 {
		t.Fatalf("preview persisted early: %v", fake.methods())
	}
	r.finish("Hello world")
	finals := fake.callsFor("sendRichMessage")
	if len(finals) != 1 {
		t.Fatalf("final sends = %d, want 1 (calls %v)", len(finals), fake.methods())
	}
	rm, _ := finals[0].body["rich_message"].(map[string]any)
	if rm["markdown"] != "Hello world" {
		t.Fatalf("final markdown = %v", rm["markdown"])
	}
	// The final real send replaces the draft: no refresh may
	// resurrect the slot below it.
	if !r.draftDone || r.draftLive {
		t.Fatalf("draft not retired by final: done=%v live=%v", r.draftDone, r.draftLive)
	}
	r.mu.Lock()
	r.draftLastPush = time.Now().Add(-time.Minute)
	r.mu.Unlock()
	if r.draftStale() {
		t.Fatal("retired draft reported stale; refresh would resurrect it after the final")
	}
}

func TestPlainDraftFallbackWhenRichDraftRefused(t *testing.T) {
	fake := &draftTelegram{failRich: true}
	r := newDraftRenderer(t, fake, 43)
	waitForCalls(t, fake, "sendMessageDraft", 1) // placeholder
	r.content("partial answer")
	waitForCalls(t, fake, "sendMessageDraft", 2)
	r.content(" grows")
	waitForCalls(t, fake, "sendMessageDraft", 3)
	if got := len(fake.callsFor("sendRichMessageDraft")); got != 1 {
		t.Fatalf("rich draft attempts = %d, want 1 before latching plain", got)
	}
	plain := fake.callsFor("sendMessageDraft")
	if len(plain) != 3 {
		t.Fatalf("plain drafts = %d, want placeholder plus 2 prose (calls %v)", len(plain), fake.methods())
	}
	if plain[1].body["text"] != "partial answer" || plain[1].body["can_stop"] != true {
		t.Fatalf("plain draft body = %v", plain[1].body)
	}
	for _, draft := range plain {
		if draft.body["draft_id"] != plain[0].body["draft_id"] {
			t.Fatalf("plain draft id changed mid-reply: %v", fake.methods())
		}
	}
}

func TestLegacyEditFallbackWhenDraftsRefused(t *testing.T) {
	fake := &draftTelegram{failRich: true, failPlain: true}
	r := newDraftRenderer(t, fake, 44)
	r.content("fallback answer")
	waitForCalls(t, fake, "sendRichMessage", 1)
	if !r.draftUnavailable {
		t.Fatal("both draft endpoints refused should latch draftUnavailable")
	}
	if got := len(fake.callsFor("sendRichMessage")); got != 1 {
		t.Fatalf("legacy preview sends = %d, want 1 (calls %v)", got, fake.methods())
	}
	r.content(" more")
	waitForCalls(t, fake, "editMessageText", 1)
	// One refused placeholder, or rich plus plain if the first
	// prose beat the placeholder render; either way the latch
	// means no further draft attempts.
	attempts := len(fake.callsFor("sendRichMessageDraft")) + len(fake.callsFor("sendMessageDraft"))
	if attempts < 1 || attempts > 2 {
		t.Fatalf("draft attempts = %d, want the refused opening only", attempts)
	}
	r.content(" still more")
	time.Sleep(50 * time.Millisecond)
	if got := len(fake.callsFor("sendRichMessageDraft")) + len(fake.callsFor("sendMessageDraft")); got != attempts {
		t.Fatalf("draft attempts after latch = %d, want no retries past %d", got, attempts)
	}
}

func TestStoppedGenerationCancelsMatchingRunOnly(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 45)
	ctx, cancel := context.WithCancel(context.Background())
	r.setCancel(cancel)
	r.content("generating")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	r.mu.Lock()
	draftID := r.draftID
	r.mu.Unlock()
	if draftID == 0 {
		t.Fatal("no draft id after render")
	}
	if handleStoppedGeneration(45, 0, draftID+1) {
		t.Fatal("stale draft id must not cancel the run")
	}
	select {
	case <-ctx.Done():
		t.Fatal("run cancelled by a non-matching stop")
	default:
	}
	if !handleStoppedGeneration(45, 0, draftID) {
		t.Fatal("matching stop should cancel the run")
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("run context not cancelled by stop")
	}
	if !r.isStopped() {
		t.Fatal("renderer should report stopped")
	}
}

func TestDraftFragmentPublishesAtToolBoundary(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 46)
	r.content("interim prose")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	firstDraft := r.draftID
	placeholdersBefore := len(fake.callsFor("sendMessageDraft"))
	r.endAnswerBlock()
	if got := len(fake.callsFor("sendRichMessage")); got != 1 {
		t.Fatalf("fragment sends = %d, want 1 (calls %v)", got, fake.methods())
	}
	if r.draftID != firstDraft || r.streamContent != "" {
		t.Fatalf("draft identity must survive the boundary: draftID=%d content=%q", r.draftID, r.streamContent)
	}
	// The fragment send removed the slot; the empty Thinking
	// placeholder must already be back underneath it, same id,
	// before any next prose arrives. This is the ghost-space fix.
	placeholders := fake.callsFor("sendMessageDraft")
	if len(placeholders) != placeholdersBefore+1 {
		t.Fatalf("placeholder not restored at boundary, calls %v", fake.methods())
	}
	last := placeholders[len(placeholders)-1]
	if last.body["text"] != "" || last.body["can_stop"] != true {
		t.Fatalf("restored placeholder = %v, want empty text with stop button", last.body)
	}
	if int64(last.body["draft_id"].(float64)) != firstDraft {
		t.Fatalf("placeholder id = %v, want the reply's one id %d", last.body["draft_id"], firstDraft)
	}
	r.content("next block")
	waitForCalls(t, fake, "sendRichMessageDraft", 2)
	if r.draftID != firstDraft {
		t.Fatalf("next block draft id = %d, want the same id %d", r.draftID, firstDraft)
	}
}

func TestStoppedDraftPartialIsPreserved(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 47)
	r.content("half an answer")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	r.resolvePreview()
	sends := fake.callsFor("sendRichMessage")
	if len(sends) != 1 {
		t.Fatalf("partial sends = %d, want 1 (calls %v)", len(sends), fake.methods())
	}
	rm, _ := sends[0].body["rich_message"].(map[string]any)
	if rm["markdown"] != "half an answer" {
		t.Fatalf("preserved partial = %v", rm["markdown"])
	}
}

func TestGroupRendererNeverDrafts(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, -100123)
	if r.draftEnabled {
		t.Fatal("group renderer must not stream drafts")
	}
}

func TestAllowedUpdatesIncludeStoppedGeneration(t *testing.T) {
	decoded, err := url.QueryUnescape(allowedUpdatesParam)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decoded, `"stopped_message_generation"`) {
		t.Fatalf("allowed_updates %s missing stopped_message_generation", decoded)
	}
}

func TestDraftResendsAfterToolMessageRemovesSlot(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 51)
	r.content("interim prose")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	// A running tool line is a real send, which removes the draft
	// slot. The unchanged interim text must be re-sent below it
	// instead of skipped, or the chat sits scrolled to blank space
	// for the whole tool call.
	r.tool("bash-1", toolLine{text: "🔄 " + toolNameToken("bash") + ">_ Run command · install it"})
	waitForCalls(t, fake, "sendRichMessageDraft", 2)
	drafts := fake.callsFor("sendRichMessageDraft")
	if drafts[0].body["draft_id"] != drafts[1].body["draft_id"] {
		t.Fatalf("resent draft id changed: %v then %v", drafts[0].body["draft_id"], drafts[1].body["draft_id"])
	}
	methods := fake.methods()
	toolAt, resentAt := -1, -1
	for i, method := range methods {
		if method == "sendRichMessage" && toolAt < 0 {
			toolAt = i
		}
		if method == "sendRichMessageDraft" && i > 0 {
			resentAt = i
		}
	}
	if toolAt < 0 || resentAt < toolAt {
		t.Fatalf("draft resend must follow the tool send, calls %v", methods)
	}
}

func TestDraftSendSerializesAgainstBlockBoundary(t *testing.T) {
	fake := &draftTelegram{
		delayRich:   make(chan struct{}),
		richStarted: make(chan struct{}),
	}
	r := newDraftRenderer(t, fake, 52)
	r.content("fragment prose")
	<-fake.richStarted
	done := make(chan struct{})
	go func() {
		r.endAnswerBlock()
		close(done)
	}()
	// The boundary must wait for the in-flight draft send, so the
	// fragment publish lands after it and retires the slot, never
	// before it with the draft recreating itself underneath.
	select {
	case <-done:
		t.Fatal("block boundary overtook an in-flight draft send")
	case <-time.After(150 * time.Millisecond):
	}
	close(fake.delayRich)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("block boundary never completed")
	}
	methods := fake.methods()
	// Prose draft, fragment publish, placeholder back underneath
	// (the opening placeholder may have merged into the prose
	// draft): the boundary never overtook the in-flight draft,
	// and the slot was restored rather than retired.
	if len(methods) > 0 && methods[0] == "sendMessageDraft" {
		methods = methods[1:]
	}
	want := []string{"sendRichMessageDraft", "sendRichMessage", "sendMessageDraft"}
	if len(methods) != len(want) {
		t.Fatalf("calls %v, want %v", methods, want)
	}
	for i := range want {
		if methods[i] != want[i] {
			t.Fatalf("calls %v, want %v", methods, want)
		}
	}
	if !r.draftLive || r.draftDone {
		t.Fatal("fragment publish should restore the placeholder, not retire the draft")
	}
}

func TestFinalAnswerSendsInsteadOfEditingWhenDraftLive(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 53)
	r.content("first block")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	r.endAnswerBlock()
	if got := len(fake.callsFor("sendRichMessage")); got != 1 {
		t.Fatalf("fragment sends = %d, want 1 (calls %v)", got, fake.methods())
	}
	r.content(" grows")
	waitForCalls(t, fake, "sendRichMessageDraft", 2)
	// The final supersedes the fragment, but a live draft slot is
	// retired by a send, not by completing the fragment in place.
	r.finish("first block grows")
	if got := len(fake.callsFor("sendRichMessage")); got != 2 {
		t.Fatalf("final sends = %d, want fragment plus final (calls %v)", got, fake.methods())
	}
	if got := len(fake.callsFor("deleteMessage")); got != 1 {
		t.Fatalf("fragment deletes = %d, want 1 (calls %v)", got, fake.methods())
	}
	if r.draftLive {
		t.Fatal("final send should retire the draft slot")
	}
}

func TestFragmentPublishFailureKeepsDraftSlot(t *testing.T) {
	fake := &draftTelegram{failSendRich: true}
	r := newDraftRenderer(t, fake, 54)
	r.content("interim prose")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	firstID := r.draftID
	r.endAnswerBlock()
	if r.draftID != firstID || !r.draftLive {
		t.Fatalf("failed publish must keep the slot: id %d -> %d live %v", firstID, r.draftID, r.draftLive)
	}
	fake.mu.Lock()
	fake.failSendRich = false
	fake.mu.Unlock()
	r.content("next block")
	waitForCalls(t, fake, "sendRichMessageDraft", 2)
	drafts := fake.callsFor("sendRichMessageDraft")
	if drafts[0].body["draft_id"] != drafts[1].body["draft_id"] {
		t.Fatalf("next block stacked a new slot: %v then %v", drafts[0].body["draft_id"], drafts[1].body["draft_id"])
	}
}

func TestDraftPreviewHeightCappedByLines(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		b.WriteString("line\n")
	}
	capped := capDraftPreview(b.String())
	if lines := strings.Count(capped, "\n") + 1; lines > draftPreviewMaxLines+1 {
		t.Fatalf("capped preview has %d lines, want at most %d", lines, draftPreviewMaxLines+1)
	}
	if got := capDraftPreview("a\n\n\n\n\nb"); got != "a\n\nb" {
		t.Fatalf("blank runs not collapsed: %q", got)
	}
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 55)
	r.content(b.String())
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	draft := fake.callsFor("sendRichMessageDraft")[0]
	rm, _ := draft.body["rich_message"].(map[string]any)
	markdown, _ := rm["markdown"].(string)
	if lines := strings.Count(markdown, "\n") + 1; lines > draftPreviewMaxLines+1 {
		t.Fatalf("sent draft has %d lines, want at most %d", lines, draftPreviewMaxLines+1)
	}
}

func TestDraftRefreshMarginAndStaleDetection(t *testing.T) {
	if draftRefreshAfter > 5*time.Second {
		t.Fatalf("draftRefreshAfter = %v, want a wide margin under the 30s expiry", draftRefreshAfter)
	}
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 56)
	r.content("waiting on a tool")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	if r.draftStale() {
		t.Fatal("fresh draft reported stale")
	}
	r.mu.Lock()
	r.draftLastPush = time.Now().Add(-draftRefreshAfter - time.Second)
	r.mu.Unlock()
	if !r.draftStale() {
		t.Fatal("draft past the refresh age not reported stale")
	}
	// The placeholder refreshes too: empty content during a long
	// tool call is exactly when the slot must not expire.
	r.endAnswerBlock()
	r.mu.Lock()
	r.draftLastPush = time.Now().Add(-draftRefreshAfter - time.Second)
	r.mu.Unlock()
	if !r.draftStale() {
		t.Fatal("placeholder past the refresh age not reported stale")
	}
}

func TestResolveEmptyDraftShrinksSlot(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 57)
	r.content("shown then cleared")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	r.mu.Lock()
	r.streamContent = ""
	r.mu.Unlock()
	r.resolvePreview()
	plain := fake.callsFor("sendMessageDraft")
	if len(plain) != 1 {
		t.Fatalf("shrink drafts = %d, want 1 (calls %v)", len(plain), fake.methods())
	}
	if plain[0].body["text"] != "" || plain[0].body["can_stop"] != false {
		t.Fatalf("shrink payload = %v, want empty text and no stop button", plain[0].body)
	}
	if r.draftLive {
		t.Fatal("resolved slot should not stay live")
	}
}

// TestPlaceholderUnderToolLineAfterFragment is the screenshot
// scenario: interim prose, fragment published at the tool boundary,
// tool summary line sent, then a long tool call. The chat must show
// the Thinking placeholder below the tool line on the reply's one
// draft id, never blank space where a retired slot used to be.
func TestPlaceholderUnderToolLineAfterFragment(t *testing.T) {
	fake := &draftTelegram{}
	r := newDraftRenderer(t, fake, 58)
	r.content("Let me check how lgr handles authentication in this")
	waitForCalls(t, fake, "sendRichMessageDraft", 1)
	oneID := r.draftID
	r.endAnswerBlock()
	r.tool("bash-1", toolLine{text: "🔄 " + toolNameToken("bash") + ">_ checking lgr authentication options"})
	// Placeholder after the fragment, then again below the tool
	// line whose send removed it: at least two restorations, all
	// empty text on the one id, the last one after the tool send.
	deadline := time.Now().Add(3 * time.Second)
	for {
		methods := fake.methods()
		lastDraft, lastSend := -1, -1
		for i, method := range methods {
			if method == "sendMessageDraft" {
				lastDraft = i
			}
			if method == "sendRichMessage" {
				lastSend = i
			}
		}
		if lastDraft > lastSend && lastSend >= 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("placeholder never restored below the tool line, calls %v", methods)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, draft := range fake.callsFor("sendMessageDraft") {
		if int64(draft.body["draft_id"].(float64)) != oneID {
			t.Fatalf("placeholder id changed mid-reply: %v", fake.methods())
		}
		if draft.body["text"] != "" {
			t.Fatalf("placeholder text = %v, want empty Thinking placeholder", draft.body["text"])
		}
	}
	if r.draftID != oneID || r.draftDone {
		t.Fatalf("draft retired mid-run: id=%d done=%v", r.draftID, r.draftDone)
	}
}
