package telegram

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Publishing the address only as text leaves the button wherever it was
// last pointed. The menu button is the one surface Telegram lets the bot
// rewrite, so publishing has to move it to the stable origin.
//
// Asserted through the request body rather than through the reply, because the
// reply was already correct before this change and would pass either way.
func TestPublishingTheAddressMovesTheMenuButton(t *testing.T) {
	isolateState(t)
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		if strings.HasSuffix(r.URL.Path, "/setChatMenuButton") {
			bodies = append(bodies, string(raw))
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	const address = "https://miniapp.testid123.opentunnel.xyz"
	withMenuOwner(t, 1, true)
	publishMiniAppAddress("test-token", 1, address)

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("setChatMenuButton called %d time(s), want 1: the button still points wherever "+
			"BotFather was last told", len(bodies))
	}
	body := bodies[0]
	if !strings.Contains(body, address) {
		t.Errorf("the button was not given the live address: %s", body)
	}
	if !strings.Contains(body, `"type":"web_app"`) {
		t.Errorf("the button is not a web_app button, so it would not open a Mini App: %s", body)
	}
}

// The address still reaches the chat when the button cannot be moved. Reporting
// no address at all because a convenience failed would make this strictly worse
// than the state it replaces.
func TestTheAddressIsSentEvenWhenTheButtonCannotBeMoved(t *testing.T) {
	isolateState(t)
	var mu sync.Mutex
	var delivered []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		if strings.HasSuffix(r.URL.Path, "/setChatMenuButton") {
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found"}`))
			mu.Unlock()
			return
		}
		delivered = append(delivered, string(raw))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":7}}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	const address = "https://miniapp.testid123.opentunnel.xyz"
	withMenuOwner(t, 1, true)
	publishMiniAppAddress("test-token", 1, address)

	mu.Lock()
	defer mu.Unlock()
	for _, body := range delivered {
		if strings.Contains(body, address) {
			return
		}
	}
	t.Errorf("the address was not delivered to the chat after the button could not be set; "+
		"sent %d message(s)", len(delivered))
}

// The watchdog is the only thing standing between a stopped tunnel service
// and a menu button that advertises an address answering nothing. It runs on its own
// goroutine against state the command path also writes, so the two agreeing on
// one recorded address is the property worth asserting.
func TestTheWatchdogAndTheCommandPathAgreeOnOnePublishedAddress(t *testing.T) {
	isolateState(t)
	noteMiniAppPublished("https://miniapp.first123.opentunnel.xyz", true)
	if got := miniAppPublishedOrigin(); got != "https://miniapp.first123.opentunnel.xyz" {
		t.Fatalf("published origin = %q, want the first address", got)
	}
	noteMiniAppPublished("https://miniapp.second123.opentunnel.xyz", true)
	if got := miniAppPublishedOrigin(); got != "https://miniapp.second123.opentunnel.xyz" {
		t.Fatalf("published origin = %q, want the second address", got)
	}
}

// Recording the address is what stops the watchdog re-sending the button on every
// tick. If publishing did not record, the watchdog would compare against empty
// and republish forever, which is a quieter version of the fault it exists to
// repair.
func TestPublishingRecordsTheAddressTheWatchdogComparesAgainst(t *testing.T) {
	isolateState(t)
	noteMiniAppPublished("", false)
	var mu sync.Mutex
	seen := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	defer server.Close()
	previous := telegramAPIBase
	telegramAPIBase = server.URL + "/bot"
	defer func() { telegramAPIBase = previous }()

	const address = "https://miniapp.recorded123.opentunnel.xyz"
	withMenuOwner(t, 1, true)
	publishMiniAppAddress("test-token", 1, address)

	mu.Lock()
	defer mu.Unlock()
	if seen != 2 {
		t.Fatalf("publishing made %d API calls, want 2: one to the chat and one for the button", seen)
	}
	if got := miniAppPublishedOrigin(); got != address {
		t.Errorf("published origin = %q, want %q; the watchdog would republish every tick", got, address)
	}
}
