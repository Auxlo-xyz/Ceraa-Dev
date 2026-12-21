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
	mu        sync.Mutex
	calls     []draftCall
	failRich  bool
	failPlain bool
	nextID    int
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
			(method == "sendMessageDraft" && d.failPlain)
		d.nextID++
		id := 900 + d.nextID
		d.mu.Unlock()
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
		t.Fatalf("draft ids %v then %v, want one non-zero id per block", firstID, secondID)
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
}

func TestPlainDraftFallbackWhenRichDraftRefused(t *testing.T) {
	fake := &draftTelegram{failRich: true}
	r := newDraftRenderer(t, fake, 43)
	r.content("partial answer")
	waitForCalls(t, fake, "sendMessageDraft", 1)
	r.content(" grows")
	waitForCalls(t, fake, "sendMessageDraft", 2)
	if got := len(fake.callsFor("sendRichMessageDraft")); got != 1 {
		t.Fatalf("rich draft attempts = %d, want 1 before latching plain", got)
	}
	plain := fake.callsFor("sendMessageDraft")
	if len(plain) != 2 {
		t.Fatalf("plain drafts = %d, want 2 (calls %v)", len(plain), fake.methods())
	}
	if plain[0].body["text"] != "partial answer" || plain[0].body["can_stop"] != true {
		t.Fatalf("plain draft body = %v", plain[0].body)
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
	if got := len(fake.callsFor("sendRichMessageDraft")) + len(fake.callsFor("sendMessageDraft")); got != 2 {
		t.Fatalf("draft attempts after latch = %d, want no retries", got)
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
	r.endAnswerBlock()
	if got := len(fake.callsFor("sendRichMessage")); got != 1 {
		t.Fatalf("fragment sends = %d, want 1 (calls %v)", got, fake.methods())
	}
	if r.draftID != 0 || r.streamContent != "" {
		t.Fatalf("block not retired: draftID=%d content=%q", r.draftID, r.streamContent)
	}
	r.content("next block")
	waitForCalls(t, fake, "sendRichMessageDraft", 2)
	if r.draftID == 0 || r.draftID == firstDraft {
		t.Fatalf("next block draft id = %d, want fresh non-zero", r.draftID)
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
