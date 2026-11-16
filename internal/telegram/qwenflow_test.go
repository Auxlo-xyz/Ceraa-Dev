package telegram

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ceraa/internal/qwenauth"
	"ceraa/internal/secret"
	"ceraa/internal/telegram/menus"
)

// isolateQwenSecrets points the credential store at a temp directory: the
// login flow mints a machine id into it, and a test must not plant one in the
// live install.
func isolateQwenSecrets(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := secret.Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
}

type qwenNotifications struct {
	mu   sync.Mutex
	seen []string
}

func (n *qwenNotifications) snapshot() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.seen...)
}

func captureQwenNotify(t *testing.T) *qwenNotifications {
	t.Helper()
	seen := &qwenNotifications{}
	original := qwenNotify
	qwenNotify = func(token string, chatID int64, text string, kb map[string]any) {
		seen.mu.Lock()
		seen.seen = append(seen.seen, text)
		seen.mu.Unlock()
	}
	t.Cleanup(func() { qwenNotify = original })
	return seen
}

// The button existing and being handled are separate facts.
func TestProviderQwenCallbackReachesTheEntryPoint(t *testing.T) {
	var mu sync.Mutex
	called := 0
	original := qwenEntryPoint
	qwenEntryPoint = func(token string, chatID int64) {
		mu.Lock()
		called++
		mu.Unlock()
	}
	t.Cleanup(func() { qwenEntryPoint = original })

	var query callbackQuery
	if err := json.Unmarshal([]byte(`{"id":"1","data":"provider:qwen","message":{"chat":{"id":5151},"message_id":5}}`), &query); err != nil {
		t.Fatalf("callback: %v", err)
	}
	handleCallback("test-token", &query)

	mu.Lock()
	defer mu.Unlock()
	if called != 1 {
		t.Errorf("provider:qwen reached the entry point %d time(s); the button is dead", called)
	}
}

// "Sign in again" must start a fresh login, not silently do nothing.
func TestQwenReloginStartsALogin(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	isolateQwenSecrets(t)
	seen := captureQwenNotify(t)

	originalPoll := qwenPollLogin
	qwenPollLogin = func(*qwenauth.Manager, *qwenauth.Flow) error { return nil }
	defer func() { qwenPollLogin = originalPoll }()

	// Qwen's Start registers the device code over HTTP, unlike Qoder's
	// locally minted flow, so the login server is a fake that answers the
	// register call and nothing else; the poll is stubbed above.
	device := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"device_code":"dc-1","user_code":"ABCD-1234",` +
			`"verification_uri":"https://chat.qwen.ai/device",` +
			`"verification_uri_complete":"https://chat.qwen.ai/device?code=ABCD-1234",` +
			`"interval":1,"expires_in":300}`))
	}))
	defer device.Close()

	originalBegin := qwenBeginLogin
	qwenBeginLogin = func() (*qwenauth.Manager, *qwenauth.Flow, error) {
		mgr := qwenauth.NewManagerWithOptions(qwenauth.Endpoints{Base: device.URL}, "test-client", device.Client())
		flow, err := mgr.Start()
		return mgr, flow, err
	}
	defer func() { qwenBeginLogin = originalBegin }()

	var query callbackQuery
	if err := json.Unmarshal([]byte(`{"id":"1","data":"provider:qwen:relogin","message":{"chat":{"id":5151},"message_id":5}}`), &query); err != nil {
		t.Fatalf("callback: %v", err)
	}
	handleCallback("test-token", &query)

	deadline := time.Now().Add(5 * time.Second)
	for {
		// The poll runs in the background, so the login message arrives
		// after the callback returns, and so does the terminal report.
		// Waiting for both is what keeps restore() from racing that
		// goroutine: the terminal notify is the last thing it sends, and it
		// reads the provider state before sending it, so seeing it here
		// orders that read ahead of the restore. Without this the test
		// returns while the goroutine is still reading providers, and the
		// cleanup write races it.
		notified := seen.snapshot()
		joined := strings.Join(notified, "\n")
		if strings.Contains(joined, "chat.qwen.ai/device") && len(notified) >= 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("provider:qwen:relogin sent no login instructions; notified:\n%v", seen.snapshot())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A finished login with an owner switches provider when that is still wanted.
func TestQwenLoginSuccessActivates(t *testing.T) {
	restore := stubBothState(t)
	defer restore()
	seen := captureQwenNotify(t)

	// Mirror production: the user was on opencode when they tapped switch, so
	// the owned login still wants the switch when it lands.
	if err := providers.setActive("opencode"); err != nil {
		t.Fatal(err)
	}
	trackQwenFlow("flow-1", 5151, true, "opencode")
	deliverQwenTerminal("test-token", "flow-1", true, "")

	if got := providers.active(); got != "qwen" {
		t.Errorf("active = %q after a successful owned login; want qwen", got)
	}
	joined := strings.Join(seen.snapshot(), "\n")
	if !strings.Contains(joined, "Qwen provider activated") {
		t.Errorf("no activation confirmation; notified:\n%v", seen.snapshot())
	}
	if _, ok := qwenFlowOwnerOf("flow-1"); ok {
		t.Error("the flow was not cleared after delivery")
	}
}

// A failed login tells the chat plainly instead of going quiet.
func TestQwenLoginFailureNotifies(t *testing.T) {
	seen := captureQwenNotify(t)

	trackQwenFlow("flow-2", 5151, true, "opencode")
	deliverQwenTerminal("test-token", "flow-2", false, "the user declined")

	joined := strings.Join(seen.snapshot(), "\n")
	if !strings.Contains(joined, "did not complete") {
		t.Errorf("no failure report; notified:\n%v", seen.snapshot())
	}
}

// A login nobody owns is logged, not delivered nowhere.
func TestQwenLoginWithoutOwnerIsDropped(t *testing.T) {
	seen := captureQwenNotify(t)
	deliverQwenTerminal("test-token", "no-such-flow", true, "")
	if got := seen.snapshot(); len(got) != 0 {
		t.Errorf("an ownerless login notified the chat: %v", got)
	}
}

// The model list is scoped to Qwen: directory keys route the encrypted
// endpoint, and a foreign name would write a profile the endpoint rejects.
func TestQwenModelMenuIsScopedToQwen(t *testing.T) {
	menu := strings.Join(flattenButtons(menus.SubscriptionModelMenu("qwen")), "\n")
	for _, want := range []string{"qwen3.8-max", "qwen3-coder-plus"} {
		if !strings.Contains(menu, want) {
			t.Errorf("the Qwen model list does not offer %q:\n%s", want, menu)
		}
	}
	for _, foreign := range []string{"grok", "gpt-", "Gemini", "Claude", "DeepSeek-V3", "Sonnet", "Opus"} {
		if strings.Contains(menu, foreign) {
			t.Errorf("the Qwen model list contains %q:\n%s", foreign, menu)
		}
	}
	if !strings.Contains(menu, "provider:qwen:model:") {
		t.Errorf("Qwen model buttons do not route back through Qwen:\n%s", menu)
	}
}

// Qwen routes resolve like every other switchable provider.
func TestQwenCallbackShapes(t *testing.T) {
	for data, kind := range map[string]providerRouteKind{
		"provider:qwen":            providerRouteActivate,
		"provider:qwen:models":     providerRouteModels,
		"provider:qwen:relogin":    providerRouteRelogin,
		"provider:qwen:model:Auto": providerRoutePickModel,
	} {
		provider, got, _ := routeProviderCallback(data)
		if provider != "qwen" || got != kind {
			t.Errorf("%q routed to (%q, %v); the button is dead", data, provider, got)
		}
	}
}
