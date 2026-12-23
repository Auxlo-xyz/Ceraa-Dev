// Package codexauth implements ChatGPT Codex sign-in for Ceraa.
//
// OpenAI's Codex device authorization is not RFC 8628. A bespoke pair of
// endpoints mints a short user code, the user types it at a verification page,
// and a poll hands back an authorization code together with the PKCE verifier
// minted alongside it. That pair is then exchanged at the ordinary OAuth token
// endpoint, so the resulting credentials are the same as a browser redirect
// would produce.
//
// The flow is done over HTTP rather than by driving the `codex` CLI. Shelling out
// means parsing a human-readable prompt off a process that blocks until a person
// acts, and it makes the login impossible on any host that does not happen to
// have the binary installed.
//
// The flow's loop, registry and terminal reporting are the shared device manager
// (internal/oauthdevice) running with Codex's two bespoke stages as hooks; this
// package keeps only what is genuinely Codex's: the JSON request shapes, the
// exchange, the credential persistence, and the chat presentation.
package codexauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/internal/authstore"
	"ceraa/internal/httppool"
	"ceraa/internal/oauthdevice"
	"ceraa/internal/secret"
)

// Endpoints for the device flow and the token exchange.
const (
	userCodeURL    = "https://auth.openai.com/api/accounts/deviceauth/usercode"
	deviceTokenURL = "https://auth.openai.com/api/accounts/deviceauth/token"
	oauthTokenURL  = "https://auth.openai.com/oauth/token"
	// verificationURL is where the user types the code. It is not the same host
	// path as the API endpoints.
	verificationURL = "https://auth.openai.com/codex/device"
	// redirectURI the device-issued authorization code is bound to. It must match
	// exactly or the exchange is rejected.
	redirectURI = "https://auth.openai.com/deviceauth/callback"

	// defaultClientID is the published Codex client. It is a public client, so
	// there is no secret to keep.
	defaultClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

	// pendingCode is what the poll returns while the user has not yet approved.
	pendingCode = "deviceauth_authorization_pending"

	// defaultPollSeconds is used when the server omits or garbles the interval.
	defaultPollSeconds = 5
	// maxLifetime caps a flow regardless of what the server claims, because a
	// device code that outlives this has stopped being useful.
	maxLifetime = 15 * time.Minute
	// refreshMargin refreshes before expiry rather than after, so a token is never
	// used in the moment it lapses.
	refreshMargin = 5 * time.Minute
)

// Status is the Codex flow outcome vocabulary. Terminal values alias
// the shared device-login words; waiting is Codex's own. There is no
// approved state: nothing ever assigned it.
type Status string

const (
	StatusWaiting   Status = "waiting"
	StatusSucceeded Status = Status(oauthdevice.StatusSucceeded)
	StatusFailed    Status = Status(oauthdevice.StatusFailed)
	StatusCanceled  Status = Status(oauthdevice.StatusCanceled)
)

// Credential keys in the encrypted store.
const (
	keyAccessToken  = "codex_access_token"
	keyRefreshToken = "codex_refresh_token"
	keyExpiresAt    = "codex_expires_at"
	keyIDToken      = "codex_id_token"
	keyAccountID    = "codex_account_id"
)

// startHint is the prerequisite a user must know before waiting, because when
// the setting is off the poll simply never succeeds.
const startHint = "ChatGPT security settings must have \"Enable device code authorization for Codex\" turned on."

// Endpoints holds the URLs, overridable so a test can point the whole flow at a
// local server.
type Endpoints struct {
	UserCode    string
	DeviceToken string
	OAuthToken  string
}

// DefaultEndpoints are the production endpoints.
func DefaultEndpoints() Endpoints {
	return Endpoints{UserCode: userCodeURL, DeviceToken: deviceTokenURL, OAuthToken: oauthTokenURL}
}

// Error is a device-flow failure with a code the user can act on.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func newError(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// IsPending reports whether a failure just means the user has not approved yet.
func IsPending(err error) bool {
	var flowErr *Error
	if errors.As(err, &flowErr) {
		return flowErr.Code == pendingCode
	}
	return false
}

// ErrorCode returns the machine-readable code of a flow failure.
func ErrorCode(err error) string {
	var flowErr *Error
	if errors.As(err, &flowErr) {
		return flowErr.Code
	}
	return ""
}

// tokenResponse is the OAuth token set.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
	IDToken      string `json:"id_token"`
}

// State is a consistent copy of a flow, taken under the lock.
type State struct {
	FlowID   string
	UserCode string
	AuthURL  string
	Status   Status
	Message  string
	// Hint carries the one thing the user most needs to know, such as the
	// account setting that has to be enabled before this can ever succeed.
	Hint string
}

// Flow is one device login in progress. The shared device manager owns the flow;
// this wrapper renders it in Codex's own words for the chat.
type Flow struct {
	of *oauthdevice.Flow
}

// Snapshot returns the current state.
func (f *Flow) Snapshot() State {
	return stateFromSnapshot(f.of.Snapshot())
}

// ResultMessage renders a flow for a chat.
func (f *Flow) ResultMessage() string { return renderStatus(f.Snapshot()) }

// InlineKeyboardJSON is the Telegram keyboard for a flow.
//
// Every state gets a way forward. The keyboard used to be cleared on failure and
// on cancel, which left the user looking at a dead message with nothing to press
// and no route back to the provider menu except typing a command.
func (f *Flow) InlineKeyboardJSON() ([]byte, error) {
	return KeyboardJSONForState(f.Snapshot())
}

// stateFromSnapshot maps the shared manager's status into Codex's own words, and
// attaches the hint the user needs at each stage.
func stateFromSnapshot(snap oauthdevice.Snapshot) State {
	state := State{
		FlowID:   snap.ID,
		UserCode: snap.UserCode,
		AuthURL:  snap.VerificationURL,
		Message:  snap.Message,
	}
	switch snap.Status {
	case oauthdevice.StatusPending:
		state.Status = StatusWaiting
		state.Hint = startHint
	case oauthdevice.StatusCanceled:
		state.Status = StatusCanceled
	case oauthdevice.StatusSucceeded:
		state.Status = StatusSucceeded
	default:
		state.Status = StatusFailed
		state.Hint = failureHint(snap.Message)
	}
	return state
}

// failureHint surfaces the account setting behind the common refusal, so the
// user is told which switch to flip rather than handed a generic failure.
func failureHint(message string) string {
	if strings.Contains(message, "device") {
		return "Check that \"Enable device code authorization for Codex\" is on in ChatGPT security settings."
	}
	return ""
}

// Manager runs device logins.
type Manager struct {
	mu    sync.Mutex
	oauth *oauthdevice.Manager

	client    *http.Client
	endpoints Endpoints
	clientID  string
	// now is a seam so expiry can be tested without waiting.
	now func() time.Time
	// firstPoll overrides the poll cadence when set, so a test can exercise the
	// loop without real waits. Zero means the server's own interval governs.
	firstPoll time.Duration
}

// NewManager creates a manager for the real endpoints.
func NewManager() *Manager {
	return NewManagerWithOptions(DefaultEndpoints(), defaultClientID, httppool.With(30*time.Second))
}

// NewManagerWithOptions creates a manager with explicit endpoints and a client.
func NewManagerWithOptions(endpoints Endpoints, clientID string, client *http.Client) *Manager {
	if clientID == "" {
		clientID = defaultClientID
	}
	if client == nil {
		client = httppool.With(30 * time.Second)
	}
	return &Manager{
		client:    client,
		endpoints: endpoints,
		clientID:  clientID,
		now:       time.Now,
	}
}

// deviceManager builds, once, the shared manager that runs the flow, with
// Codex's two bespoke stages as hooks and its pending code in the dialect.
func (m *Manager) deviceManager() *oauthdevice.Manager {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.oauth == nil {
		m.oauth = oauthdevice.NewManager(oauthdevice.Config{
			ProviderID: "codex",
			ClientID:   m.clientID,
			Endpoints:  oauthdevice.Endpoints{DeviceCode: m.endpoints.UserCode, Token: m.endpoints.OAuthToken},
			HTTPClient: m.client,
			Now:        func() time.Time { return m.now() },
			Dialect:    oauthdevice.Dialect{PendingCode: pendingCode},
			// The cadence override is read per Start, so a test can set
			// firstPoll after construction and still be heard.
			PollIntervalOverride:  m.firstPoll,
			DeviceRequestOverride: m.requestDeviceGrant,
			DevicePollOverride:    m.pollForApproval,
		})
	}
	return m.oauth
}

// Start mints a user code and begins polling for approval in the background.
//
// It returns as soon as the code is minted, which is the whole point: the user
// needs the code before they can do anything, and the approval takes minutes.
func (m *Manager) Start() (*Flow, error) {
	oauth, err := m.deviceManager().Start(context.Background())
	if err != nil {
		return nil, err
	}
	return &Flow{of: oauth}, nil
}

// requestDeviceGrant mints the code the user types. It is the request hook the
// shared manager calls: the request is JSON, the response echoes its own field
// names, and the verification URL is fixed by the provider, so no combination of
// dialect fields can name the shape.
func (m *Manager) requestDeviceGrant(ctx context.Context, _ *http.Client) (oauthdevice.DeviceGrant, error) {
	var body struct {
		ClientID     string `json:"client_id"`
		ExpiresAt    string `json:"expires_at"`
		Interval     any    `json:"interval"`
		DeviceAuthID string `json:"device_auth_id"`
		UserCode     string `json:"user_code"`
	}
	body.ClientID = m.clientID
	if err := m.postJSON(ctx, m.endpoints.UserCode, body, &body); err != nil {
		return oauthdevice.DeviceGrant{}, err
	}
	if body.DeviceAuthID == "" || body.UserCode == "" {
		return oauthdevice.DeviceGrant{}, newError("request_failed",
			"the device authorization response was missing a device id or user code")
	}
	expires := m.now().Add(maxLifetime)
	if parsed, err := time.Parse(time.RFC3339, body.ExpiresAt); err == nil && parsed.After(m.now()) {
		if parsed.Before(expires) {
			expires = parsed
		}
	}
	return oauthdevice.DeviceGrant{
		DeviceCode:      body.DeviceAuthID,
		UserCode:        body.UserCode,
		VerificationURL: verificationURL,
		ExpiresAt:       expires,
		Interval:        pollInterval(body.Interval),
	}, nil
}

// pollForApproval asks once whether the code has been approved, exchanging the
// device-issued authorization code for tokens when it was. It is the poll hook
// the shared manager calls: the poll is JSON, outstanding approval answers 403
// or 404 with the pending code, and a 429 or a 5xx is treated as "not yet"
// rather than a refusal.
func (m *Manager) pollForApproval(ctx context.Context, grant oauthdevice.DeviceGrant) (oauthdevice.Token, error) {
	payload := map[string]string{
		"device_auth_id": grant.DeviceCode,
		"user_code":      grant.UserCode,
	}
	var response struct {
		AuthorizationCode string `json:"authorization_code"`
		CodeVerifier      string `json:"code_verifier"`
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return oauthdevice.Token{}, err
	}
	raw, status, err := m.postRaw(ctx, m.endpoints.DeviceToken, encoded)
	if err != nil {
		// The shared loop reports a transport failure as a failed login, which is
		// what the previous bespoke loop did too.
		return oauthdevice.Token{}, err
	}
	if status == http.StatusOK {
		if err := json.Unmarshal(raw, &response); err != nil {
			return oauthdevice.Token{}, newError("request_failed", "could not read the authorization response")
		}
		if response.AuthorizationCode == "" || response.CodeVerifier == "" {
			return oauthdevice.Token{}, newError("request_failed", "approval succeeded but no authorization code was returned")
		}
		return m.exchange(ctx, response.AuthorizationCode, response.CodeVerifier)
	}
	// Approval outstanding answers 403, occasionally 404, with the pending code.
	// Only a different code is terminal.
	providerCode, message := readProviderError(raw, status)
	if providerCode == pendingCode || (providerCode == "" && message == "") {
		return oauthdevice.Token{}, &oauthdevice.PollError{Code: pendingCode, Message: "waiting for approval"}
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		return oauthdevice.Token{}, &oauthdevice.PollError{Code: pendingCode, Message: "waiting for approval"}
	}
	if message == "" {
		message = fmt.Sprintf("device authorization failed (HTTP %d)", status)
	}
	return oauthdevice.Token{}, &oauthdevice.PollError{Code: providerCode, Message: message}
}

// exchange trades the device-issued authorization code and its PKCE verifier for
// tokens, at the ordinary OAuth endpoint, and stores them.
func (m *Manager) exchange(ctx context.Context, code, verifier string) (oauthdevice.Token, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)
	form.Set("client_id", m.clientID)

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoints.OAuthToken, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthdevice.Token{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")

	response, err := httppool.NoRedirect(m.client).Do(request)
	if err != nil {
		return oauthdevice.Token{}, newError("request_failed", "could not reach the login server, so that sign-in did not finish. Try again in a moment.")
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode >= 300 {
		providerCode, message := readProviderError(raw, response.StatusCode)
		if message == "" {
			message = fmt.Sprintf("token exchange failed (HTTP %d)", response.StatusCode)
		}
		return oauthdevice.Token{}, newError(providerCode, "%s", message)
	}
	var tokens tokenResponse
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return oauthdevice.Token{}, newError("request_failed", "could not read the token response")
	}
	if err := storeTokens(tokens, m.now()); err != nil {
		return oauthdevice.Token{}, err
	}
	token := oauthdevice.Token{
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		TokenType:    tokens.TokenType,
	}
	if tokens.ExpiresIn > 0 {
		token.ExpiresAt = m.now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	}
	return token, nil
}

// storeTokens writes the token set to the encrypted store. The refresh token is
// written only when the response carries one, because OpenAI rotates it and the
// new one must replace the old.
func storeTokens(tokens tokenResponse, now time.Time) error {
	if tokens.AccessToken == "" {
		return newError("request_failed", "the token response contained no access token")
	}
	if err := secret.Set(keyAccessToken, tokens.AccessToken); err != nil {
		return err
	}
	if tokens.IDToken != "" {
		_ = secret.Set(keyIDToken, tokens.IDToken)
		if accountID := accountIDFromJWT(tokens.IDToken); accountID != "" {
			_ = secret.Set(keyAccountID, accountID)
		}
	}
	if accountID := accountIDFromJWT(tokens.AccessToken); accountID != "" {
		_ = secret.Set(keyAccountID, accountID)
	}
	if tokens.RefreshToken != "" {
		if err := secret.Set(keyRefreshToken, tokens.RefreshToken); err != nil {
			return err
		}
	}
	if tokens.ExpiresIn > 0 {
		expires := now.Add(time.Duration(tokens.ExpiresIn) * time.Second).Unix()
		if err := secret.Set(keyExpiresAt, strconv.FormatInt(expires, 10)); err != nil {
			return err
		}
	}
	return nil
}

// refreshMu serialises refreshes.
//
// OpenAI rotates the refresh token on every use, so two concurrent refreshes
// invalidate each other and one of them is left holding a dead token. Whoever
// arrives second waits for the first rather than starting its own exchange.
var refreshMu sync.Mutex

// AccessToken returns a valid token for the manager's endpoints, refreshing it if
// it is close to expiry. It returns an empty string when nothing is stored.
//
// The refresh lives on the manager rather than only as a package function so it
// uses the configured token endpoint; a hardcoded URL cannot be pointed
// anywhere, which makes the whole path untestable.
func (m *Manager) AccessToken(ctx context.Context) (string, error) {
	stored, err := secret.Get(keyAccessToken)
	if err != nil || stored == "" {
		return "", nil
	}
	fresh, err := tokenIsFresh()
	if err != nil || fresh {
		// No usable expiry recorded, so the token is used as-is rather than
		// refreshed on every call.
		return stored, nil
	}

	refreshMu.Lock()
	defer refreshMu.Unlock()

	// Re-check under the lock: whoever refreshed while we waited has already done
	// the work, and OpenAI rotates the refresh token on every use, so a second
	// exchange would invalidate the first and leave us holding a dead token.
	stored, err = secret.Get(keyAccessToken)
	if err != nil || stored == "" {
		return "", nil
	}
	if fresh, err := tokenIsFresh(); err == nil && fresh {
		return stored, nil
	}
	refreshed, refreshErr := m.RefreshToken(ctx)
	if refreshErr != nil {
		// A refresh failure is not a reason to lock the user out of a token that
		// may still work, so the existing one is returned.
		return stored, nil
	}
	return refreshed, nil
}

// tokenIsFresh reports whether the stored expiry is comfortably in the future.
func tokenIsFresh() (bool, error) {
	raw, err := secret.Get(keyExpiresAt)
	if err != nil || raw == "" {
		return false, err
	}
	expires, convErr := strconv.ParseInt(raw, 10, 64)
	if convErr != nil {
		return false, convErr
	}
	// Refreshed before expiry rather than after, so a token is never used in the
	// moment it lapses.
	return time.Now().Before(time.Unix(expires, 0).Add(-refreshMargin)), nil
}

// RefreshToken exchanges the stored refresh token for a new token set.
func (m *Manager) RefreshToken(ctx context.Context) (string, error) {
	refresh, err := secret.Get(keyRefreshToken)
	if err != nil || refresh == "" {
		return "", newError("not_authenticated", "no Codex refresh token is stored")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refresh)
	form.Set("client_id", m.clientID)

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoints.OAuthToken, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := httppool.NoRedirect(m.client).Do(request)
	if err != nil {
		return "", newError("request_failed", "could not reach the login server, so that sign-in did not finish. Try again in a moment.")
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode >= 300 {
		providerCode, message := readProviderError(raw, response.StatusCode)
		if message == "" {
			message = fmt.Sprintf("HTTP %d", response.StatusCode)
		}
		return "", newError(providerCode, "refresh failed: %s", message)
	}
	var tokens tokenResponse
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return "", newError("request_failed", "could not read the refresh response")
	}
	if err := storeTokens(tokens, time.Now()); err != nil {
		return "", err
	}
	return tokens.AccessToken, nil
}

// AccessToken is the production convenience wrapper, using the real endpoints.
func AccessToken(ctx context.Context) (string, error) {
	return NewManager().AccessToken(ctx)
}

// Authenticated reports whether a usable token is stored.
func Authenticated() bool {
	value, err := secret.Get(keyAccessToken)
	return err == nil && value != ""
}

// Forget removes the stored credentials. Deleting a key that is not there is a
// no-op, so this is safe to call when nothing is signed in.
func Forget() error {
	for _, key := range []string{keyAccessToken, keyRefreshToken, keyExpiresAt, keyIDToken, keyAccountID} {
		if err := secret.Delete(key); err != nil {
			return err
		}
	}
	return nil
}

// SetOnComplete registers a callback invoked once when a flow reaches a terminal
// state: succeeded, failed or cancelled.
//
// A caller that needs to know how a login ended must use this. Polling Check
// cannot work, because a finished flow is no longer live, so the poller sees
// either "in progress" or "no such flow" and never the outcome.
func (m *Manager) SetOnComplete(fn func(State)) {
	m.deviceManager().SetOnComplete(func(snap oauthdevice.Snapshot) {
		if fn == nil {
			return
		}
		fn(stateFromSnapshot(snap))
	})
}

// Check returns a live flow.
//
// A flow that has already finished is not live and returns an error. Callers
// wanting the terminal state should have kept the State delivered to their
// SetOnComplete callback.
func (m *Manager) Check(flowID string) (*Flow, error) {
	oauth, err := m.deviceManager().Check(flowID)
	if err != nil {
		return nil, fmt.Errorf("flow %q is not active", flowID)
	}
	if stateFromSnapshot(oauth.Snapshot()).Status != StatusWaiting {
		return nil, fmt.Errorf("flow %q is not active", flowID)
	}
	return &Flow{of: oauth}, nil
}

// Cancel stops a flow. It is idempotent, because the cancel button remains on
// screen after a flow ends and a second tap is a normal thing to do.
func (m *Manager) Cancel(flowID string) error {
	if _, err := m.Check(flowID); err != nil {
		return nil
	}
	return m.deviceManager().Cancel(flowID)
}

// ListFlows returns flows still in progress.
func (m *Manager) ListFlows() []*Flow {
	var flows []*Flow
	for _, oauth := range m.deviceManager().ListFlows() {
		if stateFromSnapshot(oauth.Snapshot()).Status == StatusWaiting {
			flows = append(flows, &Flow{of: oauth})
		}
	}
	return flows
}

// KeyboardJSONForState renders the keyboard for a state.
//
// Exported because a caller holding a State rather than a Flow still needs to
// offer the right buttons, and because the state-to-keyboard mapping is the part
// worth testing directly: it is where a dead end hides.
func KeyboardJSONForState(state State) ([]byte, error) {
	switch state.Status {
	case StatusSucceeded:
		// Nothing left to approve. Offer the switch rather than a check that
		// would report success again.
		return json.Marshal(map[string]any{
			"inline_keyboard": [][]map[string]any{
				{{"text": "✅ Use Codex now", "callback_data": "codex:activate"}},
			},
		})
	case StatusFailed:
		return json.Marshal(map[string]any{
			"inline_keyboard": [][]map[string]any{
				{{"text": "🔁 Try again", "callback_data": "codex:login"}},
			},
		})
	case StatusCanceled:
		return json.Marshal(map[string]any{
			"inline_keyboard": [][]map[string]any{
				{{"text": "🔁 Start sign-in again", "callback_data": "codex:login"}},
			},
		})
	}
	return json.Marshal(map[string]any{
		"inline_keyboard": [][]map[string]any{
			{{"text": "🔗 Open Authorization Page", "url": state.AuthURL}},
			{
				{"text": "✓ Check Login Status", "callback_data": "codex:check:" + state.FlowID},
				{"text": "✗ Cancel", "callback_data": "codex:cancel:" + state.FlowID},
			},
		},
	})
}

func renderStatus(state State) string {
	var b strings.Builder
	switch state.Status {
	case StatusSucceeded:
		b.WriteString("✅ Signed in to Codex. It is ready to use.")
	case StatusFailed:
		b.WriteString("❌ That Codex sign-in did not work. Nothing was saved. Try again from Provider.")
	case StatusCanceled:
		b.WriteString("✗ Sign-in cancelled. Nothing was saved.")
	default:
		b.WriteString("🔐 Codex Device Login\n\n")
		fmt.Fprintf(&b, "1. Open %s\n", state.AuthURL)
		fmt.Fprintf(&b, "2. Enter code: <code>%s</code>\n", state.UserCode)
		b.WriteString("3. Approve it, then tap 'Check Login Status'")
	}
	if state.Hint != "" {
		b.WriteString("\n\n")
		b.WriteString(state.Hint)
	}
	return b.String()
}

// postJSON sends and receives JSON in one call.
func (m *Manager) postJSON(ctx context.Context, url string, in, out any) error {
	encoded, err := json.Marshal(in)
	if err != nil {
		return err
	}
	raw, status, err := m.postRaw(ctx, url, encoded)
	if err != nil {
		return err
	}
	if status >= 300 {
		code, message := readProviderError(raw, status)
		if message == "" {
			message = fmt.Sprintf("HTTP %d", status)
		}
		return newError(code, "%s", message)
	}
	return json.Unmarshal(raw, out)
}

// postRaw sends an already-encoded body. It must not encode again: doing so
// turned a JSON body into a base64 string, which the API rejects.
func (m *Manager) postRaw(ctx context.Context, url string, encoded []byte) ([]byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encoded))
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := httppool.NoRedirect(m.client).Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return raw, response.StatusCode, nil
}

// readProviderError pulls { "error": { "code", "message" } } off a failure body.
// An unparseable body reads as transient, so a flow keeps waiting rather than
// failing on something it cannot understand.
func readProviderError(raw []byte, status int) (code, message string) {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return "", ""
	}
	code = authstore.FirstNonEmpty(envelope.Error.Code, envelope.Code)
	message = authstore.FirstNonEmpty(envelope.Error.Message, envelope.Message)
	if code == "" && message == "" && status == 0 {
		return "", ""
	}
	return code, message
}

// pollInterval reads the server's cadence, which arrives as either a number or a
// string of seconds.
func pollInterval(raw any) time.Duration {
	var seconds float64
	switch value := raw.(type) {
	case float64:
		seconds = value
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			seconds = 0
		} else {
			seconds = parsed
		}
	}
	if seconds <= 0 {
		seconds = defaultPollSeconds
	}
	return time.Duration(seconds * float64(time.Second))
}

// SignOut removes the stored Codex grant. No provider revoke endpoint is
// called; the local credential is what Ceraa can actually withdraw.
func SignOut() error {
	for _, key := range []string{keyAccessToken, keyRefreshToken, keyExpiresAt, keyIDToken, keyAccountID} {
		if err := secret.Delete(key); err != nil {
			return err
		}
	}
	return nil
}

// AccountID returns the ChatGPT account id from stored auth, decoding the
// id/access token JWT claim when older installs never stored it separately.
func AccountID() string {
	if value, err := secret.Get(keyAccountID); err == nil && value != "" {
		return value
	}
	for _, key := range []string{keyIDToken, keyAccessToken} {
		if value, err := secret.Get(key); err == nil {
			if accountID := accountIDFromJWT(value); accountID != "" {
				_ = secret.Set(keyAccountID, accountID)
				return accountID
			}
		}
	}
	return ""
}

func accountIDFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
		AccountID string `json:"chatgpt_account_id"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	if claims.Auth.AccountID != "" {
		return claims.Auth.AccountID
	}
	return claims.AccountID
}
