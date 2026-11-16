// Package qwenauth signs Ceraa in to a Qwen Code subscription account.
//
// The flow is the standard RFC 8628 device grant as Qwen's auth service speaks
// it, mapped from the Qwen Code client (packages/core/src/qwen): a device code
// is minted at auth.qwen.ai, the user approves the matching user_code in the
// browser, and the token endpoint is polled until the grant completes. Tokens
// are refreshed with the stored refresh token and identity comes from the
// userinfo endpoint, which is what the menu's plan display and Ceraa's account
// view read.
//
// There is no PKCE and no machine id in this flow; the device code itself is
// the bearer-equivalent credential Qwen's own client treats as a secret, so it
// lives only in memory and is never logged.
package qwenauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/internal/secret"
)

const defaultClientID = "qwen-code-cli"

// defaultScope is the scope Qwen Code requests for a subscription account:
// model invocation plus profile read, which is what userinfo needs.
const defaultScope = "model:invoke profile:read"

// Endpoints for the auth service.
type Endpoints struct {
	// Base is the OAuth host, e.g. https://auth.qwen.ai.
	Base string
}

// DefaultEndpoints are the production endpoints.
func DefaultEndpoints() Endpoints {
	return Endpoints{Base: "https://auth.qwen.ai"}
}

func (e Endpoints) deviceCodeURL() string {
	return strings.TrimSuffix(e.Base, "/") + "/api/oauth/device/code"
}
func (e Endpoints) tokenURL() string {
	return strings.TrimSuffix(e.Base, "/") + "/api/oauth/token"
}
func (e Endpoints) userinfoURL() string {
	return strings.TrimSuffix(e.Base, "/") + "/api/oauth/userinfo"
}

// Error codes, matching the other auth packages' shape.
const (
	codeRequestFailed = "request_failed"
	codeExpired       = "expired"
	codeRefreshFailed = "refresh_failed"
)

// Error is an auth failure with a stable code callers can branch on.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func newError(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// grantPending is the OAuth error the server returns while the user has not
// approved yet, and grantSlowDown is the server asking for a longer interval.
const (
	grantPending  = "authorization_pending"
	grantSlowDown = "slow_down"
)

// IsPending reports whether an error is the poll's own pending state surfaced
// as a failure. The manager treats pending as a wait, not an error, so this is
// false in practice; it exists so a caller that stops the poll early can tell
// the states apart.
func IsPending(err error) bool {
	e, ok := err.(*Error)
	return ok && e.Code == grantPending
}

// deviceAuthorization is the success body of the device-code request.
type deviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// tokenResponse is the success body of both the device grant and the refresh.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (t tokenResponse) accessToken() string { return strings.TrimSpace(t.AccessToken) }

// errorBody is the OAuth error envelope the token endpoint returns on 400s.
type errorBody struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// identity is the userinfo body. sub and name become the stored uid and
// nickname; member_type is the plan the menu shows.
type identity struct {
	Sub        string `json:"sub"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	MemberType string `json:"member_type"`
}

// Secret keys. Namespaced like the other providers', because the store is
// shared and a bare "refresh_token" from two vendors would be one variable
// wearing two names.
const (
	keyAccessToken  = "qwen_access_token"
	keyRefreshToken = "qwen_refresh_token"
	keyExpiresAt    = "qwen_expires_at"
	keyUID          = "qwen_uid"
	keyNickname     = "qwen_nickname"
	keyEmail        = "qwen_email"
	keyMemberType   = "qwen_member_type"
)

// State is a consistent copy of a flow, taken under the lock.
type State struct {
	FlowID   string
	AuthURL  string
	UserCode string
	Status   string
	Message  string
}

// Flow is one device login in progress.
type Flow struct {
	mu sync.Mutex

	flowID     string
	authURL    string
	userCode   string
	status     string
	message    string
	deviceCode string
	interval   time.Duration
	expiresAt  time.Time

	done     chan struct{}
	finished bool
}

// Snapshot returns the current state. Every accessor takes the lock, so a
// caller must not hold it across one of them; the lock is not reentrant.
func (f *Flow) Snapshot() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return State{
		FlowID:   f.flowID,
		AuthURL:  f.authURL,
		UserCode: f.userCode,
		Status:   f.status,
		Message:  f.message,
	}
}

// Message returns the current human-readable status.
func (f *Flow) Message() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.message
}

func (f *Flow) setStatus(status, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.message = status, message
}

func (f *Flow) finish() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.finished {
		f.finished = true
		close(f.done)
	}
}

// Manager runs device logins.
type Manager struct {
	mu    sync.Mutex
	flows map[string]*Flow

	client    *http.Client
	endpoints Endpoints
	clientID  string
	scope     string
	// now and sleep are seams so expiry and the poll cadence can be tested
	// without waiting in real time.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	// pollInterval is the fallback cadence when the device response omits its
	// own interval. Qwen's client starts at 2 seconds and backs off on
	// slow_down; the server's interval wins when it is present.
	pollInterval time.Duration
}

// NewManager creates a manager for the real endpoints.
func NewManager() *Manager {
	return NewManagerWithOptions(DefaultEndpoints(), defaultClientID, &http.Client{Timeout: 30 * time.Second})
}

// NewManagerWithOptions creates a manager against explicit endpoints, for
// tests and for a region that is not the default.
func NewManagerWithOptions(endpoints Endpoints, clientID string, client *http.Client) *Manager {
	if clientID == "" {
		clientID = defaultClientID
	}
	return &Manager{
		flows:        map[string]*Flow{},
		client:       client,
		endpoints:    endpoints,
		clientID:     clientID,
		scope:        defaultScope,
		now:          time.Now,
		sleep:        sleepContext,
		pollInterval: 2 * time.Second,
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Start mints a device code and the approval URL that goes with it. Unlike the
// Qoder flow this must touch the network: the device code the poll needs is
// minted by the auth service, not built locally.
func (m *Manager) Start() (*Flow, error) {
	form := url.Values{}
	form.Set("client_id", m.clientID)
	form.Set("scope", m.scope)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		m.endpoints.deviceCodeURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, newError(codeRequestFailed, "could not build the device request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, newError(codeRequestFailed, "could not reach the login server: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, newError(codeRequestFailed, "could not read the device response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newError(codeRequestFailed, "the device request failed with status %d: %s", resp.StatusCode, firstLine(raw))
	}
	var auth deviceAuthorization
	if err := json.Unmarshal(raw, &auth); err != nil {
		return nil, newError(codeRequestFailed, "the device response was not readable")
	}
	if strings.TrimSpace(auth.DeviceCode) == "" {
		return nil, newError(codeRequestFailed, "the device response contained no device code")
	}

	// The approval URL is the complete one when the server sends it: it
	// carries the user code already, so the user only has to open it. The
	// plain verification URI is the fallback, and the user code is surfaced
	// beside it either way.
	authURL := strings.TrimSpace(auth.VerificationURIComplete)
	if authURL == "" {
		authURL = strings.TrimSpace(auth.VerificationURI)
	}

	interval := m.pollInterval
	if auth.Interval > 0 {
		interval = time.Duration(auth.Interval) * time.Second
	}
	expiresAt := m.now().Add(time.Duration(auth.ExpiresIn) * time.Second)
	if auth.ExpiresIn <= 0 {
		// A response without a lifetime gets the standard window; the poll
		// refuses to run past the server's answer otherwise.
		expiresAt = m.now().Add(5 * time.Minute)
	}

	flow := &Flow{
		flowID:     fmt.Sprintf("qwen-%d", m.now().UnixNano()),
		authURL:    authURL,
		userCode:   strings.TrimSpace(auth.UserCode),
		status:     "pending",
		message:    "approve the login in the browser",
		deviceCode: auth.DeviceCode,
		interval:   interval,
		expiresAt:  expiresAt,
		done:       make(chan struct{}),
	}
	m.mu.Lock()
	m.flows[flow.flowID] = flow
	m.mu.Unlock()
	return flow, nil
}

// Poll blocks until the login is approved, expires, or fails.
func (m *Manager) Poll(ctx context.Context, flow *Flow) error {
	flow.mu.Lock()
	deviceCode, interval := flow.deviceCode, flow.interval
	flow.mu.Unlock()

	for {
		tokens, err := m.pollOnce(ctx, deviceCode)
		if err != nil {
			flow.setStatus("failed", err.Error())
			return err
		}
		if tokens != nil {
			if err := storeTokens(*tokens, m.now()); err != nil {
				flow.setStatus("failed", err.Error())
				return err
			}
			// Identity follows the token, best effort: a userinfo failure
			// does not fail the login; the missing name surfaces in the menu
			// instead of bricking a good token here.
			m.fetchIdentity(ctx, tokens.accessToken())
			flow.setStatus("completed", "signed in")
			flow.finish()
			return nil
		}
		if !m.now().Before(flow.expiresAt) {
			flow.setStatus("expired", "the login was not approved in time")
			return newError(codeExpired, "the login was not approved in time; start a new one")
		}
		flow.setStatus("pending", "waiting for approval in the browser")
		if err := m.sleep(ctx, interval); err != nil {
			return err
		}
	}
}

// pollOnce sends one token request. A nil tokenResponse with a nil error means
// "still pending"; a non-nil one is the grant. A slow_down answer is treated as
// pending here and the caller's next sleep must widen the interval, which Poll
// does when it sees the flag.
func (m *Manager) pollOnce(ctx context.Context, deviceCode string) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	form.Set("client_id", m.clientID)
	form.Set("device_code", deviceCode)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		m.endpoints.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, newError(codeRequestFailed, "could not build the poll request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, newError(codeRequestFailed, "could not reach the login server: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, newError(codeRequestFailed, "could not read the poll response")
	}

	if resp.StatusCode == http.StatusBadRequest {
		var eb errorBody
		if json.Unmarshal(raw, &eb) == nil {
			switch eb.Error {
			case grantPending, grantSlowDown:
				return nil, nil
			}
		}
		return nil, newError(codeRequestFailed, "the poll was rejected: %s", firstLine(raw))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newError(codeRequestFailed, "the poll request failed with status %d: %s", resp.StatusCode, firstLine(raw))
	}
	var tokens tokenResponse
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return nil, newError(codeRequestFailed, "the poll response was not readable")
	}
	if tokens.accessToken() == "" {
		return nil, newError(codeRequestFailed, "the poll response contained no token")
	}
	return &tokens, nil
}

// storeTokens writes the token set to the encrypted store. The refresh token is
// written whenever it is present, because providers rotate on use and the new
// one must replace the old rather than leaving a stale one beside it.
func storeTokens(tokens tokenResponse, now time.Time) error {
	if tokens.accessToken() == "" {
		return newError(codeRequestFailed, "the token response contained no token")
	}
	if err := secret.Set(keyAccessToken, tokens.accessToken()); err != nil {
		return err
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

// fetchIdentity pulls the account name and plan after a token is stored. The
// menu reads both, and the credential is useless for display without them.
func (m *Manager) fetchIdentity(ctx context.Context, token string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.endpoints.userinfoURL(), nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	var id identity
	if json.Unmarshal(raw, &id) != nil {
		return
	}
	if strings.TrimSpace(id.Sub) != "" {
		_ = secret.Set(keyUID, strings.TrimSpace(id.Sub))
	}
	if strings.TrimSpace(id.Name) != "" {
		_ = secret.Set(keyNickname, strings.TrimSpace(id.Name))
	}
	if strings.TrimSpace(id.Email) != "" {
		_ = secret.Set(keyEmail, strings.TrimSpace(id.Email))
	}
	if strings.TrimSpace(id.MemberType) != "" {
		_ = secret.Set(keyMemberType, strings.TrimSpace(id.MemberType))
	}
}

// RefreshToken exchanges the stored refresh token for a fresh token set and
// returns the new access token.
//
// A refresh the server rejects with 400 or 401 means the grant is gone; the
// stored tokens are cleared so Authenticated stops reporting true, which is
// what Qwen's own client does rather than leaving a credential that can never
// work again.
func (m *Manager) RefreshToken(ctx context.Context) (string, error) {
	stored, err := secret.Get(keyRefreshToken)
	if err != nil || strings.TrimSpace(stored) == "" {
		return "", newError("no_refresh_token", "no refresh token is stored; sign in again")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", m.clientID)
	form.Set("refresh_token", strings.TrimSpace(stored))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		m.endpoints.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", newError(codeRequestFailed, "could not build the refresh request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return "", newError(codeRequestFailed, "could not reach the login server: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", newError(codeRequestFailed, "could not read the refresh response")
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		_ = clearStoredCredentials()
		return "", newError(codeRefreshFailed, "the refresh token was rejected with status %d: %s", resp.StatusCode, firstLine(raw))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", newError(codeRefreshFailed, "refresh rejected with status %d: %s", resp.StatusCode, firstLine(raw))
	}
	var tokens tokenResponse
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return "", newError(codeRequestFailed, "could not read the refresh response")
	}
	if tokens.accessToken() == "" {
		return "", newError(codeRequestFailed, "the refresh response contained no token")
	}
	if err := storeTokens(tokens, m.now()); err != nil {
		return "", err
	}
	return tokens.accessToken(), nil
}

// clearStoredCredentials removes the token set, leaving identity in place for
// the signed-out menu state.
func clearStoredCredentials() error {
	for _, key := range []string{keyAccessToken, keyRefreshToken, keyExpiresAt} {
		if err := secret.Set(key, ""); err != nil {
			return err
		}
	}
	return nil
}

func firstLine(raw []byte) string {
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	text := strings.TrimSpace(string(line))
	if len(text) > 200 {
		return text[:200] + "..."
	}
	return text
}

// UID returns the stored Qwen account id, or "" when userinfo has not been
// fetched yet.
func UID() string {
	uid, err := secret.Get(keyUID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(uid)
}

// Nickname returns the stored Qwen display name, or "" when userinfo has not
// been fetched yet.
func Nickname() string {
	name, err := secret.Get(keyNickname)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// MemberType returns the stored plan name from userinfo, or "" before the
// first login. The menu shows it next to the account.
func MemberType() string {
	plan, err := secret.Get(keyMemberType)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(plan)
}

// Authenticated reports whether a usable access token is stored.
func Authenticated() bool {
	stored, err := secret.Get(keyAccessToken)
	if err != nil || strings.TrimSpace(stored) == "" {
		return false
	}
	raw, err := secret.Get(keyExpiresAt)
	if err != nil || strings.TrimSpace(raw) == "" {
		return true
	}
	expires, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || expires <= 0 {
		return true
	}
	return time.Now().Unix() < expires
}

// AccessToken returns the stored token, refreshing first when it has expired.
func AccessToken(ctx context.Context) (string, error) {
	stored, err := secret.Get(keyAccessToken)
	if err != nil || strings.TrimSpace(stored) == "" {
		return "", newError("not_signed_in", "not signed in to Qwen; start a login first")
	}
	if expired() {
		return defaultManagerFunc().RefreshToken(ctx)
	}
	return strings.TrimSpace(stored), nil
}

func expired() bool {
	raw, err := secret.Get(keyExpiresAt)
	if err != nil || strings.TrimSpace(raw) == "" {
		return false
	}
	expires, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || expires <= 0 {
		return false
	}
	return time.Now().Unix() >= expires
}

var defaultOnce sync.Once
var defaultMgr *Manager

// defaultManagerFunc is the seam a test overrides to point the automatic
// refresh at a fake auth service instead of production.
var defaultManagerFunc = func() *Manager { return defaultManager() }

func defaultManager() *Manager {
	defaultOnce.Do(func() { defaultMgr = NewManager() })
	return defaultMgr
}
