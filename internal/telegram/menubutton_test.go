package telegram

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The address is stable, but nothing serves it during the startup window,
// so the button Telegram is holding has to be taken back to a plain label
// before the handshake, or a tap in that window fails and reads as Ceraa
// being down.
// withMenuOwner pins the resolved owner and the global-clear latch for a
// menu button test, restoring both after.
func withMenuOwner(t *testing.T, id int64, globalCleared bool) {
	t.Helper()
	previousOwner := resolvedOwnerID.Load()
	previousCleared := globalMenuButtonCleared.Load()
	setResolvedOwnerID(id)
	globalMenuButtonCleared.Store(globalCleared)
	t.Cleanup(func() {
		resolvedOwnerID.Store(previousOwner)
		globalMenuButtonCleared.Store(previousCleared)
	})
}

func TestClearChatMenuButtonDropsTheWebApp(t *testing.T) {
	withMenuOwner(t, 4242, false)
	var bodies []string
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()

	if err := clearChatMenuButton("t", miniAppMenuButtonStartingText); err != nil {
		t.Fatalf("clear: %s", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("clear made %d calls, want global clear plus owner clear: %v", len(bodies), bodies)
	}
	if strings.Contains(bodies[0], "chat_id") || strings.Contains(bodies[0], "web_app") {
		t.Errorf("global clear must carry no chat_id and no web_app: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"chat_id":4242`) {
		t.Errorf("owner clear not scoped to owner chat: %s", bodies[1])
	}
	for _, body := range bodies {
		if !strings.Contains(body, "Ceraa") {
			t.Errorf("menu button body does not carry the Ceraa name: %s", body)
		}
	}
	var sent struct {
		MenuButton struct {
			Type   string `json:"type"`
			Text   string `json:"text"`
			WebApp any    `json:"web_app"`
		} `json:"menu_button"`
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("body %s: %s", body, err)
	}
	if sent.MenuButton.Type != "default" {
		t.Errorf("menu_button type = %q, want default", sent.MenuButton.Type)
	}
	if sent.MenuButton.WebApp != nil {
		t.Errorf("cleared button still carries a web_app: %v", sent.MenuButton.WebApp)
	}
	if !strings.Contains(sent.MenuButton.Text, "starting") {
		t.Errorf("label %q does not say the surface is starting", sent.MenuButton.Text)
	}
	// No emoji. The button renders beside Telegram's own controls in a pill, and
	// a globe there is decoration rather than information.
	if strings.ContainsAny(sent.MenuButton.Text, "\U0001F300-\U0001FAFF\u2600-\u27BF") {
		t.Errorf("the button label carries an emoji: %q", sent.MenuButton.Text)
	}
}

// The menu button is named Ceraa in every state, plain text with no emoji.
func TestTheMenuButtonIsNamedCeraa(t *testing.T) {
	if miniAppMenuButtonText != "Ceraa" || miniAppMenuButtonStartingText != "Ceraa (starting)" {
		t.Fatalf("menu button labels = %q / %q, want Ceraa / Ceraa (starting)",
			miniAppMenuButtonText, miniAppMenuButtonStartingText)
	}
	for _, label := range []string{miniAppMenuButtonText, miniAppMenuButtonStartingText} {
		if strings.ContainsFunc(label, isEmoji) {
			t.Errorf("button label %q carries an emoji", label)
		}
	}
	if !strings.ContainsFunc("🌐 App", isEmoji) {
		t.Error("the emoji detector does not recognise a globe, so it cannot be trusted")
	}
}

func isEmoji(r rune) bool {
	switch {
	case r >= 0x1F300 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r >= 0x1F000 && r <= 0x1F2FF:
		return true
	}
	return false
}

// A failed boot handshake must not be the last word on the button. The boot
// path clears the button to a provisional starting label before the tunnel
// handshake; when the handshake fails, the button is re-pointed to a plain
// default-type button rather than left advertising a surface that will never
// arrive, and it is never pointed at an address nothing is serving yet.
func TestBootTunnelFailureRepointsTheButton(t *testing.T) {
	withMenuOwner(t, 4242, true)
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()

	settleBootMiniAppButton("t", failingBootTunnel{})

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("setChatMenuButton calls = %d, want exactly one re-point (%v)", len(bodies), bodies)
	}
	var sent struct {
		MenuButton struct {
			Type   string `json:"type"`
			Text   string `json:"text"`
			WebApp any    `json:"web_app"`
		} `json:"menu_button"`
	}
	if err := json.Unmarshal([]byte(bodies[0]), &sent); err != nil {
		t.Fatalf("body %s: %s", bodies[0], err)
	}
	if sent.MenuButton.Type != "default" {
		t.Errorf("menu_button type = %q, want default", sent.MenuButton.Type)
	}
	if sent.MenuButton.WebApp != nil {
		t.Errorf("a failed handshake still pointed the button at a web app: %v", sent.MenuButton.WebApp)
	}
	if strings.Contains(sent.MenuButton.Text, "starting") {
		t.Errorf("the button settled on the provisional label %q", sent.MenuButton.Text)
	}
}

type failingBootTunnel struct{}

func (failingBootTunnel) StartTunnel() (string, error) {
	return "", errors.New("opentunnel could not open the tunnel")
}

// A failed boot tunnel is not left dark. The boot path declared the surface
// public, so the watchdog's sweep opens the tunnel itself and moves the
// button to whatever announces, with no /web share needed.
func TestTheWatchdogRecoversAFailedBootTunnel(t *testing.T) {
	withMenuOwner(t, 4242, false)
	noteMiniAppPublished("", false)
	defer noteMiniAppPublished("", false)

	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()

	const origin = "https://miniapp.testid123.opentunnel.xyz"
	sweepMiniAppTunnel(&stubWatcher{desired: true, ensureOrigin: origin}, "t")

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("setChatMenuButton calls = %d, want global clear plus owner re-point (%v)", len(bodies), bodies)
	}
	if strings.Contains(bodies[0], "web_app") || strings.Contains(bodies[0], origin) {
		t.Errorf("global default still advertises the tunnel URL: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"chat_id":4242`) {
		t.Errorf("web_app button not scoped to owner chat: %s", bodies[1])
	}
	var sent struct {
		MenuButton struct {
			Type   string `json:"type"`
			Text   string `json:"text"`
			WebApp struct {
				URL string `json:"url"`
			} `json:"web_app"`
		} `json:"menu_button"`
	}
	if err := json.Unmarshal([]byte(bodies[1]), &sent); err != nil {
		t.Fatalf("body %s: %s", bodies[0], err)
	}
	if sent.MenuButton.Type != "web_app" {
		t.Errorf("menu_button type = %q, want web_app", sent.MenuButton.Type)
	}
	if sent.MenuButton.Text != "Ceraa" {
		t.Errorf("published button text = %q, want Ceraa", sent.MenuButton.Text)
	}
	if sent.MenuButton.WebApp.URL != origin {
		t.Errorf("button url = %q, want the recovered origin %q", sent.MenuButton.WebApp.URL, origin)
	}
	if got := miniAppPublishedOrigin(); got != origin {
		t.Errorf("published origin = %q, want %q", got, origin)
	}
}

// The unasked rule holds. With no published tunnel and no boot-declared want,
// the sweep opens nothing and touches nothing.
func TestTheWatchdogStillStartsNoTunnelUnasked(t *testing.T) {

	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()

	w := &stubWatcher{}
	sweepMiniAppTunnel(w, "t")

	if w.ensureCalls != 0 {
		t.Errorf("EnsureTunnel calls = %d, want none: the sweep started a tunnel nobody asked for", w.ensureCalls)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 {
		t.Errorf("telegram API calls = %d, want none", requests)
	}
}

// stubWatcher stands in for the slice of the Mini App server the sweep needs.
type stubWatcher struct {
	desired      bool
	addr         string
	ensureCalls  int
	ensureOrigin string
	ensureErr    error
}

func (w *stubWatcher) TunnelAddress() string { return w.addr }
func (w *stubWatcher) TunnelDesired() bool   { return w.desired }

func (w *stubWatcher) EnsureTunnel() (string, error) {
	w.ensureCalls++
	return w.ensureOrigin, w.ensureErr
}

type okBootTunnel struct{}

func (okBootTunnel) StartTunnel() (string, error) {
	return "https://miniapp.testid123.opentunnel.xyz", nil
}

// A successful boot provision publishes the stable address. Desired
// state lives on the server alone; there is no second want flag in
// telegram to clear.
func TestSettleBootSuccessPublishes(t *testing.T) {
	withMenuOwner(t, 4242, false)
	defer noteMiniAppPublished("", false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()
	settleBootMiniAppButton("t", okBootTunnel{})
	if miniAppPublishedOrigin() == "" {
		t.Fatal("successful boot provision did not publish the origin")
	}
}

// Awake launches must stay on the Mini App origin. Telegram's
// same-origin restriction blocks WebApp methods after the splash's
// cross-origin redirect, so an always-splash button silently killed
// header color and fullscreen. Asleep launches still use the splash.
func TestMenuURLDirectWhenAwakeSplashWhenAsleep(t *testing.T) {
	t.Setenv("CERAA_WAKE", "on")
	origin := "https://miniapp.testid123.opentunnel.xyz"
	if got := miniAppMenuURL(origin, true); got != origin {
		t.Errorf("awake menu URL = %q, want direct origin", got)
	}
	if got := miniAppMenuURL(origin, false); got == origin {
		t.Errorf("asleep menu URL = direct origin, want wake splash")
	}
}
