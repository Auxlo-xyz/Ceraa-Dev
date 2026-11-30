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

// A quick tunnel's hostname is minted per boot, so the button Telegram is
// holding after a restart points at a URL that is already dead. It has to be
// taken back to a plain label before the new handshake, or every tap in the
// startup window answers 1033 and reads as Ceraa being down.
func TestClearChatMenuButtonDropsTheWebApp(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer server.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = oldBase }()

	if err := clearChatMenuButton("t", "Web (starting)"); err != nil {
		t.Fatalf("clear: %s", err)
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

// The published Web button label is plain text. A globe beside Telegram's own
// controls reads as decoration, and every path that moves the button has to say
// the same thing or it reintroduces it.
func TestTheWebButtonLabelHasNoEmoji(t *testing.T) {
	for _, label := range []string{"Web", "Web (starting)"} {
		if strings.ContainsFunc(label, isEmoji) {
			t.Errorf("button label %q carries an emoji", label)
		}
	}
	if !strings.ContainsFunc("🌐 Web", isEmoji) {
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
// path clears the button to a provisional "Web (starting)" before the tunnel
// handshake; when the handshake fails, the button is re-pointed to a plain
// default-type button rather than left advertising a surface that will never
// arrive, and it is never pointed back at the dead quick-tunnel URL a
// previous boot minted.
func TestBootTunnelFailureRepointsTheButton(t *testing.T) {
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
	return "", errors.New("cloudflared exited before announcing a hostname")
}

// A failed boot tunnel is not left dark. The boot path declared the surface
// public, so the watchdog's sweep opens the tunnel itself and moves the
// button to whatever announces, with no /web share needed.
func TestTheWatchdogRecoversAFailedBootTunnel(t *testing.T) {
	bootTunnelWanted.Store(false)
	defer bootTunnelWanted.Store(false)
	noteMiniAppPublished("")
	defer noteMiniAppPublished("")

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

	const origin = "https://fresh-tunnel.trycloudflare.com"
	bootTunnelWanted.Store(true)
	sweepMiniAppTunnel(&stubWatcher{ensureOrigin: origin}, "t")

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("setChatMenuButton calls = %d, want exactly one re-point (%v)", len(bodies), bodies)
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
	if err := json.Unmarshal([]byte(bodies[0]), &sent); err != nil {
		t.Fatalf("body %s: %s", bodies[0], err)
	}
	if sent.MenuButton.Type != "web_app" {
		t.Errorf("menu_button type = %q, want web_app", sent.MenuButton.Type)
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
	bootTunnelWanted.Store(false)
	defer bootTunnelWanted.Store(false)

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
	addr         string
	ensureCalls  int
	ensureOrigin string
	ensureErr    error
}

func (w *stubWatcher) TunnelAddress() string { return w.addr }

func (w *stubWatcher) EnsureTunnel() (string, error) {
	w.ensureCalls++
	return w.ensureOrigin, w.ensureErr
}
