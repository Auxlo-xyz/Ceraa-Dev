package telegram

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// placeholderTelegram records every Bot API call. Sends answer a
// message id, deletes and edits answer true, exactly the shapes the
// placeholder lifecycle depends on.
type placeholderTelegram struct {
	mu     sync.Mutex
	calls  []placeholderCall
	nextID int
}

type placeholderCall struct {
	method string
	body   map[string]any
}

func (f *placeholderTelegram) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.mu.Lock()
		f.calls = append(f.calls, placeholderCall{method: method, body: body})
		f.nextID++
		id := 900 + f.nextID
		f.mu.Unlock()
		if strings.HasPrefix(method, "send") {
			b, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})
			_, _ = w.Write(b)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
}

func (f *placeholderTelegram) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, call := range f.calls {
		out = append(out, call.method)
	}
	return out
}

func (f *placeholderTelegram) callsFor(method string) []placeholderCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []placeholderCall
	for _, call := range f.calls {
		if call.method == method {
			out = append(out, call)
		}
	}
	return out
}

func (f *placeholderTelegram) assertNoDrafts(t *testing.T) {
	t.Helper()
	for _, method := range f.methods() {
		if strings.HasSuffix(method, "Draft") {
			t.Fatalf("native draft transport used after revert: %v", f.methods())
		}
	}
}

func newPlaceholderRenderer(t *testing.T, fake *placeholderTelegram, chatID int64) *runRenderer {
	t.Helper()
	t.Setenv("CERAA_THINKING_PLACEHOLDER", "on")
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

func waitForPlaceholderCalls(t *testing.T, fake *placeholderTelegram, method string, want int) {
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

// The placeholder is a real "..." message, and streamed prose takes
// the legacy created-message edit path: the preview message landing
// deletes the placeholder, no draft method is ever called.
func TestPlaceholderDeletedWhenProsePreviewLands(t *testing.T) {
	fake := &placeholderTelegram{}
	r := newPlaceholderRenderer(t, fake, 42)
	r.startPlaceholder()
	sends := fake.callsFor("sendMessage")
	if len(sends) != 1 || sends[0].body["text"] != "..." {
		t.Fatalf("placeholder sends = %v, want one ... message (calls %v)", sends, fake.methods())
	}
	r.content("Hello")
	waitForPlaceholderCalls(t, fake, "sendRichMessage", 1)
	waitForPlaceholderCalls(t, fake, "deleteMessage", 1)
	deletes := fake.callsFor("deleteMessage")
	if deletes[0].body["message_id"] != float64(901) {
		t.Fatalf("deleted message = %v, want the placeholder 901", deletes[0].body["message_id"])
	}
	r.finish("Hello world")
	fake.assertNoDrafts(t)
	if got := len(fake.callsFor("deleteMessage")); got != 1 {
		t.Fatalf("placeholder deleted %d times, want exactly once (calls %v)", got, fake.methods())
	}
}

// A tool line is the first real send on a tool-first run: it deletes
// the placeholder, and nothing puts a bubble back under it for the
// rest of the tool call.
func TestPlaceholderDeletedWhenToolLineLands(t *testing.T) {
	fake := &placeholderTelegram{}
	r := newPlaceholderRenderer(t, fake, 42)
	r.startPlaceholder()
	r.tool("call-1", toolLine{text: "🔄 shell: checking things", summary: "checking things"})
	waitForPlaceholderCalls(t, fake, "deleteMessage", 1)
	r.finish("done")
	fake.assertNoDrafts(t)
	if got := len(fake.callsFor("sendMessage")); got != 1 {
		t.Fatalf("sendMessage calls = %d, want only the placeholder (calls %v)", got, fake.methods())
	}
}

// A run that produces nothing still removes its placeholder: the
// final-answer path retires it even with no answer to publish.
func TestPlaceholderDeletedOnEmptyFinish(t *testing.T) {
	fake := &placeholderTelegram{}
	r := newPlaceholderRenderer(t, fake, 42)
	r.startPlaceholder()
	r.finish("")
	if got := len(fake.callsFor("deleteMessage")); got != 1 {
		t.Fatalf("deletes = %d, want 1 (calls %v)", got, fake.methods())
	}
	fake.assertNoDrafts(t)
}

// Groups never get a placeholder, and the env switch turns it off in
// private chats.
func TestPlaceholderGating(t *testing.T) {
	fake := &placeholderTelegram{}
	group := newPlaceholderRenderer(t, fake, -100123)
	group.startPlaceholder()
	if got := len(fake.methods()); got != 0 {
		t.Fatalf("group placeholder calls = %v, want none", fake.methods())
	}

	t.Setenv("CERAA_THINKING_PLACEHOLDER", "off")
	private := newRunRenderer("token", 42)
	t.Cleanup(private.close)
	private.startPlaceholder()
	if got := len(fake.methods()); got != 0 {
		t.Fatalf("disabled placeholder calls = %v, want none", fake.methods())
	}
}
