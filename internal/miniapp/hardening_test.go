package miniapp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"ceraa/harness/event"
)

// doFrom is do with a chosen client address and host, for the per-address
// failure budget and the Host allowlist.
func doFrom(t *testing.T, handler http.Handler, method, target, initData, remote, host string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = remote
	req.Host = host
	if initData != "" {
		req.Header.Set("Authorization", "tma "+initData)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// The served page runs no third-party script and the policy says so. The
// source page names only vendored scripts; the build inlines them.
func TestNoThirdPartyScriptAndStrictCSP(t *testing.T) {
	src, err := os.ReadFile("assets/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"unpkg.com", "cdn.jsdelivr", "cdnjs", `<script src="http`} {
		if strings.Contains(string(src), banned) {
			t.Errorf("source page still references %q", banned)
		}
	}
	served, _, ok := embeddedAsset("index.html")
	if !ok {
		t.Fatal("index.html not embedded")
	}
	if strings.Contains(string(served), `<script src=`) {
		t.Errorf("served page loads an external script instead of inlining vendor/")
	}
	server, _, _ := newFixture(t, testUser)
	rec := do(t, server.Handler(), http.MethodGet, "/", "")
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'self'", "script-src 'self' 'unsafe-inline'",
		"connect-src 'self'", "object-src 'none'", "base-uri 'none'",
		"frame-ancestors 'self' https://web.telegram.org",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q missing %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-eval") {
		t.Errorf("CSP allows eval: %q", csp)
	}
}

// A DNS name that is not this surface is refused before anything else,
// shell included: that is the rebinding shape. Loopback, IP literals, the
// tunnel host shape and an operator-named host are admitted.
func TestHostAllowlistRefusesRebindingNames(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	for _, host := range []string{"evil.example", "evil.example:8787", "miniapp.evil.example", ""} {
		rec := doFrom(t, server.Handler(), http.MethodGet, "/", "", "192.0.2.1:1234", host)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("host %q = %d, want 421", host, rec.Code)
		}
	}
	for _, host := range []string{"127.0.0.1:8787", "localhost:8787", "[::1]:8787", "miniapp.abc123.opentunnel.xyz"} {
		rec := doFrom(t, server.Handler(), http.MethodGet, "/", "", "192.0.2.1:1234", host)
		if rec.Code != http.StatusOK {
			t.Errorf("host %q = %d, want 200", host, rec.Code)
		}
	}
	t.Setenv("CERAA_MINIAPP_ALLOWED_HOSTS", "dash.example.com, other.example.com")
	rec := doFrom(t, server.Handler(), http.MethodGet, "/", "", "192.0.2.1:1234", "dash.example.com")
	if rec.Code != http.StatusOK {
		t.Errorf("operator-named host = %d, want 200", rec.Code)
	}
}

// One payload mints one session. Inside the mint window the same payload
// is handed the same token, because the page's first calls race; after it
// the payload is spent, and revocation cannot be undone by replaying it.
func TestInitDataMintsOnceAndRevocationSticks(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	payload := initDataFor(t, testToken, testUser, 0)

	first := do(t, server.Handler(), http.MethodGet, "/api/sessions", payload)
	if first.Code != http.StatusOK {
		t.Fatalf("first = %d: %s", first.Code, first.Body.String())
	}
	token := first.Header().Get(sessionHeader)
	if token == "" {
		t.Fatal("no session minted")
	}
	again := do(t, server.Handler(), http.MethodGet, "/api/sessions", payload)
	if got := again.Header().Get(sessionHeader); got != token {
		t.Fatalf("replay inside mint window minted %q, want same session %q", got, token)
	}
	if len(server.sessions) != 1 {
		t.Fatalf("sessions = %d, want exactly 1", len(server.sessions))
	}

	// Age the spent record past the mint window: the payload is still
	// inside its 5 minute freshness, and must still mint nothing.
	server.sessionsMu.Lock()
	for hash, spent := range server.spentInitData {
		spent.firstSeen = time.Now().Add(-initDataMintWindow - time.Second)
		server.spentInitData[hash] = spent
	}
	server.sessionsMu.Unlock()
	if rec := do(t, server.Handler(), http.MethodGet, "/api/sessions", payload); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replay after mint window = %d, want 401", rec.Code)
	}

	// Revoke: the live session dies and the payload cannot resurrect it.
	server.RevokeSessions()
	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Authorization", "Ceraa "+token)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session = %d, want 401", rec.Code)
	}
	if rec := do(t, server.Handler(), http.MethodGet, "/api/sessions", payload); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replay after revocation = %d, want 401", rec.Code)
	}

	// A fresh launch (a different payload) mints again.
	fresh := initDataFor(t, testToken, testUser, time.Second)
	rec = do(t, server.Handler(), http.MethodGet, "/api/sessions", fresh)
	if rec.Code != http.StatusOK || rec.Header().Get(sessionHeader) == "" {
		t.Fatalf("fresh payload after revocation = %d, want 200 with a session", rec.Code)
	}
}

// The revoke endpoint ends every session, including the caller's.
func TestRevokeEndpointEndsAllSessions(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	payload := initDataFor(t, testToken, testUser, 0)
	first := do(t, server.Handler(), http.MethodGet, "/api/sessions", payload)
	token := first.Header().Get(sessionHeader)

	req := httptest.NewRequest(http.MethodPost, "/api/session/revoke", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Authorization", "Ceraa "+token)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := server.sessionUser(token); ok {
		t.Fatal("session survived its own revocation")
	}
}

// Minting is bounded per user, oldest evicted first.
func TestSessionCapEvictsOldest(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	user := &User{ID: testUser}
	var tokens []string
	for i := 0; i < maxSessionsPerUser+3; i++ {
		token, ok := server.claimSession(user, fmt.Sprintf("payload-%d", i))
		if !ok {
			t.Fatalf("claim %d refused", i)
		}
		tokens = append(tokens, token)
	}
	if len(server.sessions) != maxSessionsPerUser {
		t.Fatalf("live sessions = %d, want cap %d", len(server.sessions), maxSessionsPerUser)
	}
	if _, ok := server.sessionUser(tokens[0]); ok {
		t.Fatal("oldest session was not evicted")
	}
	if _, ok := server.sessionUser(tokens[len(tokens)-1]); !ok {
		t.Fatal("newest session missing")
	}
}

// Flooding refusals throttles the flooder's address only, and never locks
// out a valid credential, even from the same address the tunnel shares.
func TestFailureBudgetIsPerAddressAndValidCredentialsBypass(t *testing.T) {
	server, _, _ := newFixture(t, testUser)
	flooder := "192.0.2.9:1111"
	for i := 0; i < authFailureLimit; i++ {
		rec := doFrom(t, server.Handler(), http.MethodGet, "/api/sessions", "", flooder, "127.0.0.1:8787")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i, rec.Code)
		}
	}
	if rec := doFrom(t, server.Handler(), http.MethodGet, "/api/sessions", "", flooder, "127.0.0.1:8787"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over budget = %d, want 429", rec.Code)
	}
	// Another address keeps its own budget.
	if rec := doFrom(t, server.Handler(), http.MethodGet, "/api/sessions", "", "192.0.2.10:1111", "127.0.0.1:8787"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("other address = %d, want 401 not 429", rec.Code)
	}
	// The owner, arriving from the flooder's shared tunnel address with a
	// valid payload, is admitted.
	payload := initDataFor(t, testToken, testUser, 0)
	if rec := doFrom(t, server.Handler(), http.MethodGet, "/api/sessions", payload, flooder, "127.0.0.1:8787"); rec.Code != http.StatusOK {
		t.Fatalf("valid credential from flooded address = %d, want 200", rec.Code)
	}
}

// The event buffer carries this surface's session only. Another session's
// events, group runs included, never enter the replay.
func TestEventStreamIsScopedToThisSession(t *testing.T) {
	server, _, bus := newFixture(t, testUser)
	t.Cleanup(func() { _ = server.Close() })
	initData := initDataFor(t, testToken, testUser, 0)
	server.ensureLog()

	bus.Publish(event.Event{Type: event.TypeContent, SessionID: "group-session", Data: map[string]any{"delta": "secret"}})
	bus.Publish(event.Event{Type: event.TypeContent, SessionID: WebSessionID, Data: map[string]any{"delta": "mine"}})
	waitForLog(t, server, 1)
	// Give a wildcard subscriber its chance to also file the other event.
	time.Sleep(50 * time.Millisecond)
	if head := server.log.head(); head != 1 {
		t.Fatalf("log head = %d, want 1: another session's event was buffered", head)
	}
	body := readPoll(t, server, initData, "?wait=0&after=0")
	if len(body.Events) != 1 || body.Events[0].Event.SessionID != WebSessionID {
		t.Fatalf("events = %+v, want only the web session's", body.Events)
	}
}

// A non-loopback bind is refused without its own explicit yes.
func TestNonLoopbackBindNeedsExplicitOptIn(t *testing.T) {
	for address, want := range map[string]bool{
		"127.0.0.1:8787": true, "[::1]:8787": true, "localhost:8787": true,
		"0.0.0.0:8787": false, ":8787": false, "192.168.1.5:8787": false,
		"example.com:8787": false, "nonsense": false,
	} {
		if got := loopbackBind(address); got != want {
			t.Errorf("loopbackBind(%q) = %v, want %v", address, got, want)
		}
	}
	server, _, _ := newFixture(t, testUser)
	server.cfg.Address = "0.0.0.0:0"
	if err := server.Start(); err == nil {
		_ = server.Close()
		t.Fatal("non-loopback bind started without opt-in")
	}
	t.Setenv("CERAA_MINIAPP_ALLOW_REMOTE_BIND", "1")
	if err := server.Start(); err != nil {
		t.Fatalf("non-loopback bind with opt-in refused: %v", err)
	}
	_ = server.Close()
}

// The tunnel child inherits an allowlist, not the daemon's credentials.
func TestTunnelEnvScrubsCredentials(t *testing.T) {
	t.Setenv("CERAA_HOME", t.TempDir())
	t.Setenv("TELEGRAM_BOT_TOKEN", "must-not-leak")
	t.Setenv("OPENAI_API_KEY", "must-not-leak")
	t.Setenv("HTTPS_PROXY", "http://proxy.example:8080")
	env, err := tunnelEnv(false)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, banned := range []string{"TELEGRAM_BOT_TOKEN", "OPENAI_API_KEY", "must-not-leak"} {
		if strings.Contains(joined, banned) {
			t.Errorf("tunnel env carries %q", banned)
		}
	}
	if !strings.Contains(joined, "HTTPS_PROXY=http://proxy.example:8080") {
		t.Errorf("tunnel env dropped the proxy setting it may need")
	}
	if !strings.Contains(joined, "HOME=") || !strings.Contains(joined, "opentunnel") {
		t.Errorf("tunnel env lost its isolated HOME: %q", joined)
	}
}
