package qwenauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"ceraa/internal/secret"
)

// isolatedStore points the shared credential store at a fresh temp directory.
//
// The store is process-global and persists across tests, so without this a
// token stored by one test is visible to the next. That is exactly how a
// refresh test would run against a token planted by the success test and hit
// the real server.
func isolatedStore(t *testing.T) {
	t.Helper()
	t.Setenv("CERAA_HOME", t.TempDir())
	dir := os.Getenv("CERAA_HOME")
	if err := secret.Init(filepath.Join(dir, "secret.key"), filepath.Join(dir, "secrets.json")); err != nil {
		t.Fatal(err)
	}
}

// fakeIDToken wraps claims in a JWT-shaped token the identity decoder reads:
// base64url header, payload, signature.
func fakeIDToken(t *testing.T, claims string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(claims))
	return header + "." + payload + ".sig"
}

// fakeQwen is a stand-in for the auth service: it mints a device code and
// answers the poll on a script. Each handler records what the client actually
// sent so the tests assert on the wire, not on our own code.
type fakeQwen struct {
	t *testing.T
	// deviceCalls and tokenCalls count hits.
	deviceCalls, tokenCalls atomic.Int32
	// tokenScript is the ordered queue of token-endpoint answers: either a
	// status+body pair or the sentinel done Grant.
	tokenScript []tokenAnswer
	// lastPollForm and lastRefreshForm capture form bodies.
	lastPollForm    url.Values
	lastRefreshForm url.Values
	// idToken is the id_token the success grant carries; empty omits it.
	idToken string
	// refreshStatus is the status the refresh grant answers with; 0 means the
	// script's normal success path.
	refreshStatus int
}

type tokenAnswer struct {
	status int
	body   string
}

const doneGrant = "\x00done"

func (f *fakeQwen) serve(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/oauth2/device/code", func(w http.ResponseWriter, r *http.Request) {
		f.deviceCalls.Add(1)
		if r.Method != http.MethodPost {
			f.t.Errorf("device/code method = %s, want POST", r.Method)
		}
		if got := r.FormValue("client_id"); got != "test-client" {
			f.t.Errorf("device/code client_id = %q, want test-client", got)
		}
		if got := r.FormValue("scope"); got != defaultScope {
			f.t.Errorf("device/code scope = %q, want %q", got, defaultScope)
		}
		if got := r.FormValue("code_challenge_method"); got != "S256" {
			f.t.Errorf("device/code code_challenge_method = %q, want S256", got)
		}
		if r.FormValue("code_challenge") == "" {
			f.t.Error("device/code sent no code_challenge")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"device_code":"dev-1","user_code":"ABCD-1234","verification_uri":"https://chat.example/authorize","verification_uri_complete":"https://chat.example/authorize?user_code=ABCD-1234","expires_in":300,"interval":1}`))
	})
	mux.HandleFunc("/api/v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		f.tokenCalls.Add(1)
		if r.Method != http.MethodPost {
			f.t.Errorf("token method = %s, want POST", r.Method)
		}
		_ = r.ParseForm()
		switch r.FormValue("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			f.lastPollForm = r.PostForm
			answer := f.tokenScript[0]
			f.tokenScript = f.tokenScript[1:]
			if answer.body == doneGrant {
				f.tokenScript = append(f.tokenScript, tokenAnswer{status: 0, body: doneGrant})
				body := `{"access_token":"at-1","refresh_token":"rt-1","token_type":"Bearer","expires_in":3600,"scope":"openid"`
				if f.idToken != "" {
					body += `,"id_token":"` + f.idToken + `"`
				}
				body += "}"
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
				return
			}
			w.WriteHeader(answer.status)
			_, _ = w.Write([]byte(answer.body))
		case "refresh_token":
			f.lastRefreshForm = r.PostForm
			if f.refreshStatus != 0 {
				w.WriteHeader(f.refreshStatus)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"at-2","refresh_token":"rt-2","token_type":"Bearer","expires_in":3600}`))
		default:
			f.t.Errorf("token grant_type = %q", r.FormValue("grant_type"))
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func newTestManager(t *testing.T, server *httptest.Server) *Manager {
	return NewManagerWithOptions(Endpoints{Base: server.URL}, "test-client", server.Client())
}

// Start must mint a device code over the wire and prefer the complete approval
// URL, which carries the user code so the user only has to open it.
func TestStartMintsTheDeviceCodeAndTheCompleteApprovalURL(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t, idToken: fakeIDToken(t, `{"sub":"u-1","name":"Trey","member_type":"pro"}`)}
	server := fake.serve(t)

	mgr := newTestManager(t, server)
	flow, err := mgr.Start()
	if err != nil {
		t.Fatal(err)
	}
	if got := fake.deviceCalls.Load(); got != 1 {
		t.Errorf("device calls = %d, want 1", got)
	}
	snap := flow.Snapshot()
	if snap.AuthURL != "https://chat.example/authorize?user_code=ABCD-1234" {
		t.Errorf("auth URL = %q, want the complete verification URI", snap.AuthURL)
	}
	if snap.UserCode != "ABCD-1234" {
		t.Errorf("user code = %q, want ABCD-1234", snap.UserCode)
	}
	if snap.Status != "pending" {
		t.Errorf("status = %q, want pending", snap.Status)
	}
}

// The poll waits through authorization_pending, then completes, stores the
// tokens and stores the identity from the id token.
func TestPollCompletesAfterApproval(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t, idToken: fakeIDToken(t, `{"sub":"u-1","name":"Trey","email":"t@example.com","member_type":"pro"}`)}
	fake.tokenScript = []tokenAnswer{
		{status: 400, body: `{"error":"authorization_pending"}`},
		{status: 0, body: doneGrant},
	}
	server := fake.serve(t)

	mgr := newTestManager(t, server)
	mgr.sleep = func(context.Context, time.Duration) error { return nil }
	flow, err := mgr.Start()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Poll(context.Background(), flow); err != nil {
		t.Fatal(err)
	}
	if got := flow.Snapshot().Status; got != "completed" {
		t.Errorf("status = %q, want completed", got)
	}
	stored, err := secret.Get("qwen_access_token")
	if err != nil || stored != "at-1" {
		t.Errorf("access token = %q, %v, want at-1", stored, err)
	}
	if stored, _ := secret.Get("qwen_refresh_token"); stored != "rt-1" {
		t.Errorf("refresh token = %q, want rt-1", stored)
	}
	if stored, _ := secret.Get("qwen_uid"); stored != "u-1" {
		t.Errorf("uid = %q, want u-1", stored)
	}
	if stored, _ := secret.Get("qwen_nickname"); stored != "Trey" {
		t.Errorf("nickname = %q, want Trey", stored)
	}
	if stored, _ := secret.Get("qwen_member_type"); stored != "pro" {
		t.Errorf("member type = %q, want pro", stored)
	}
	if !Authenticated() {
		t.Error("Authenticated = false after a completed login")
	}
}

// A slow_down answer keeps the poll waiting rather than failing the login.
func TestPollSurvivesSlowDown(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t}
	fake.tokenScript = []tokenAnswer{
		{status: 400, body: `{"error":"slow_down"}`},
		{status: 0, body: doneGrant},
	}
	server := fake.serve(t)

	mgr := newTestManager(t, server)
	mgr.sleep = func(context.Context, time.Duration) error { return nil }
	flow, err := mgr.Start()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Poll(context.Background(), flow); err != nil {
		t.Fatal(err)
	}
	if got := flow.Snapshot().Status; got != "completed" {
		t.Errorf("status = %q, want completed", got)
	}
}

// A poll that never completes fails with the expired state, not a hang.
func TestPollExpiresWhenUnapproved(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t}
	fake.tokenScript = []tokenAnswer{
		{status: 400, body: `{"error":"authorization_pending"}`},
	}
	server := fake.serve(t)

	mgr := newTestManager(t, server)
	mgr.sleep = func(context.Context, time.Duration) error { return nil }
	// Shorten the window: expires_at is read from the flow, so rebuild it
	// through Start and pull it into the past.
	flow, err := mgr.Start()
	if err != nil {
		t.Fatal(err)
	}
	flow.mu.Lock()
	flow.expiresAt = mgr.now().Add(-time.Second)
	flow.mu.Unlock()
	if err := mgr.Poll(context.Background(), flow); err == nil {
		t.Fatal("Poll = nil, want the expiry error")
	}
	if got := flow.Snapshot().Status; got != "expired" {
		t.Errorf("status = %q, want expired", got)
	}
}

// The device grant's poll body is exactly what the server expects.
func TestPollSendsTheDeviceGrant(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t}
	fake.tokenScript = []tokenAnswer{{status: 0, body: doneGrant}}
	server := fake.serve(t)

	mgr := newTestManager(t, server)
	mgr.sleep = func(context.Context, time.Duration) error { return nil }
	flow, err := mgr.Start()
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Poll(context.Background(), flow); err != nil {
		t.Fatal(err)
	}
	if fake.lastPollForm == nil {
		t.Fatal("no poll request reached the server")
	}
	if got := fake.lastPollForm.Get("device_code"); got != "dev-1" {
		t.Errorf("device_code = %q, want dev-1", got)
	}
	if got := fake.lastPollForm.Get("client_id"); got != "test-client" {
		t.Errorf("client_id = %q, want test-client", got)
	}
}

// Refresh rotates both tokens; the new refresh token replaces the old rather
// than sitting beside it.
func TestRefreshRotatesTheTokenSet(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t}
	server := fake.serve(t)

	if err := secret.Set("qwen_refresh_token", "rt-old"); err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, server)
	token, err := mgr.RefreshToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "at-2" {
		t.Errorf("token = %q, want at-2", token)
	}
	if got := fake.lastRefreshForm.Get("refresh_token"); got != "rt-old" {
		t.Errorf("refresh request carried %q, want rt-old", got)
	}
	if stored, _ := secret.Get("qwen_refresh_token"); stored != "rt-2" {
		t.Errorf("stored refresh token = %q, want rt-2", stored)
	}
}

// A refresh the server rejects means the grant is gone: the stored tokens are
// cleared and Authenticated goes false, instead of leaving a credential that
// can never work again.
func TestRefreshRejectionClearsTheCredential(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t, refreshStatus: 401}
	server := fake.serve(t)

	if err := secret.Set("qwen_access_token", "at-stale"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("qwen_refresh_token", "rt-stale"); err != nil {
		t.Fatal(err)
	}
	mgr := newTestManager(t, server)
	if _, err := mgr.RefreshToken(context.Background()); err == nil {
		t.Fatal("RefreshToken = nil error, want the rejection")
	}
	if Authenticated() {
		t.Error("Authenticated = true after a rejected refresh")
	}
}

// AccessToken refreshes on expiry rather than returning the stale value.
func TestAccessTokenRefreshesWhenExpired(t *testing.T) {
	isolatedStore(t)
	fake := &fakeQwen{t: t}
	server := fake.serve(t)

	if err := secret.Set("qwen_access_token", "at-old"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("qwen_refresh_token", "rt-old"); err != nil {
		t.Fatal(err)
	}
	if err := secret.Set("qwen_expires_at", "1"); err != nil {
		t.Fatal(err)
	}
	restore := defaultManagerFunc
	defaultManagerFunc = func() *Manager { return newTestManager(t, server) }
	t.Cleanup(func() { defaultManagerFunc = restore })
	token, err := AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "at-2" {
		t.Errorf("token = %q, want the refreshed at-2", token)
	}
}

// An unauthenticated account reports itself plainly.
func TestNotAuthenticatedWithoutTokens(t *testing.T) {
	isolatedStore(t)
	if Authenticated() {
		t.Error("Authenticated = true on an empty store")
	}
	if _, err := AccessToken(context.Background()); err == nil {
		t.Error("AccessToken = nil error on an empty store")
	}
}

// The id token payload is JSON the identity struct actually reads; a mismatch
// between the field names and the server's would silently store nothing.
func TestIdentityFieldsMatchTheServerShape(t *testing.T) {
	var id identity
	raw := []byte(`{"sub":"s","name":"n","email":"e","member_type":"m"}`)
	if err := json.Unmarshal(raw, &id); err != nil {
		t.Fatal(err)
	}
	if id.Sub != "s" || id.Name != "n" || id.Email != "e" || id.MemberType != "m" {
		t.Errorf("identity = %+v", id)
	}
}
