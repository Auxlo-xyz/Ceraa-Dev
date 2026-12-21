// Package oauthdevice runs an OAuth 2.0 device-authorization login and keeps the
// resulting token fresh.
//
// It exists because two different agents both authenticate this way. The Nous
// Portal and xAI each publish a device-code flow with the same shape and nothing
// else in common: different issuer, different client id, different scope. The
// poll loop, the slow_down handling, the terminal states and the refresh are
// identical, so they live here once and the provider packages supply only their
// own constants.
//
// The terminal-state callback is not optional sugar. A finished flow is no
// longer observable by polling, so a caller that needs to know how a login ended
// has to be told. A status poller sees either "in progress" or "no such flow" and
// never the outcome.
package oauthdevice

import (
	"ceraa/internal/httppool"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GrantTypeDeviceCode is the RFC 8628 device authorization grant.
const GrantTypeDeviceCode = "urn:ietf:params:oauth:grant-type:device_code"

// Status is the device-login outcome vocabulary, stated once: every
// provider package aliases these instead of re-declaring the words.
type Status string

const (
	StatusPending   Status = "pending"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

// IsTerminal reports whether the login has reached an end state.
func (s Status) IsTerminal() bool {
	return s == StatusSucceeded || s == StatusFailed || s == StatusCanceled
}

// Defaults for the poll cadence, used when the server does not say.
const (
	DefaultInterval    = 5 * time.Second
	MinInterval        = 1 * time.Second
	SlowDownIncrement  = 5 * time.Second
	DefaultFlowTimeout = 30 * time.Minute
)

// MaxResponseBytes bounds what a token endpoint can make this process allocate.
const MaxResponseBytes = 1 << 20

// Endpoints are the three URLs a device flow needs. They are supplied rather
// than discovered here because discovery is a trust decision: a discovery
// document can name any host, and a login that trusts it will happily post a
// client secret and a user code to whatever it is told. Each provider package
// passes the endpoints it has verified.
type Endpoints struct {
	DeviceCode string
	Token      string
}

// DeviceGrant is what a device authorization mints, in one shape regardless of
// how the provider was asked. DeviceCode is the poll handle, UserCode is what
// the user types, and VerificationURL is where they type it. A zero ExpiresAt
// means "use the manager's default timeout", and a zero Interval means "use the
// default cadence".
type DeviceGrant struct {
	DeviceCode      string
	UserCode        string
	VerificationURL string
	ExpiresAt       time.Time
	Interval        time.Duration
}

// Config is everything provider-specific about a device login.
type Config struct {
	// ProviderID is the id stored alongside the credential, e.g. "xai".
	ProviderID string
	ClientID   string
	Scope      string
	Endpoints  Endpoints
	// HTTPClient is optional; a 20s-timeout client is used when nil.
	HTTPClient *http.Client
	// Now is optional, for tests.
	Now func() time.Time
	// Dialect describes the provider's deviations from the standard flow. The zero
	// value is the standard flow.
	Dialect Dialect

	// PollIntervalOverride replaces the poll cadence entirely when set. It is a
	// test seam: otherwise the grant's interval governs, floored at MinInterval,
	// and nothing in production should set this.
	PollIntervalOverride time.Duration

	// DeviceRequestOverride mints the grant when a provider's device
	// authorization cannot be expressed as a form-encoded request whose response
	// carries the standard fields. OpenAI's Codex is the case in point: it takes a
	// JSON body, answers with its own field names, and never returns a
	// verification URL, so no combination of Dialect fields can name the shape.
	// The override is provider code running through this manager's loop, not a
	// second loop, which is what keeps the flow machinery single.
	DeviceRequestOverride func(ctx context.Context, client *http.Client) (DeviceGrant, error)

	// DevicePollOverride asks once whether the grant was approved, for a provider
	// whose poll is not a standard token request. It must either return a Token,
	// performing any second-stage exchange itself (Codex polls for an
	// authorization code plus a provider-issued verifier and then exchanges at
	// the ordinary token endpoint), or return a *PollError whose Code tells the
	// loop to wait (authorization_pending, slow_down, or the dialect's
	// PendingCode) or to stop.
	DevicePollOverride func(ctx context.Context, grant DeviceGrant) (Token, error)

	// ErrorFromResponse reads the failure out of a non-2xx response body. The
	// default reads the RFC 6749 fields; a provider that nests them (OpenAI's
	// {"error":{"code","message"}} envelope) supplies its own reader, and then
	// every request this manager posts, token exchange and refresh included,
	// reports its failures in the provider's own words.
	ErrorFromResponse func(status int, payload map[string]any) (code, message string)
}

// Token is a successful device-flow result.
type Token struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresAt    time.Time
	// Scope is echoed by the server and is worth keeping: the refresh path needs
	// it to tell whether offline_access was actually granted, which is the usual
	// reason a refresh token never arrives.
	Scope string
	// Raw is the decoded response, because providers hang their own fields off it
	// and a caller that cannot see them cannot use them.
	Raw map[string]any
}

// Expired reports whether the token is past its expiry, allowing for skew.
//
// A zero expiry means "no expiry known", not "expired": a provider that omits
// expires_in still issues a usable token, and treating it as expired would make
// every request try to refresh a credential it cannot refresh.
func (t Token) Expired(skew time.Duration) bool {
	if t.ExpiresAt.IsZero() {
		return false
	}
	return !t.ExpiresAt.After(time.Now().Add(skew))
}

// PollError is a device-flow error that carries the OAuth error code, so the
// caller can distinguish "the user has not approved yet" from a real failure.
//
// Without the code, a pending login and a rejected one look identical and the
// user is told the login failed while it is still waiting for them.
type PollError struct {
	Code    string
	Message string
	Status  int
}

func (e *PollError) Error() string { return e.Message }

// IsPending reports whether the error means "keep waiting".
func (e *PollError) IsPending() bool {
	return e.Code == "authorization_pending" || e.Code == "slow_down"
}

// Flow is one in-flight login.
type Flow struct {
	mu              sync.RWMutex
	finished        bool
	ID              string
	ProviderID      string
	UserCode        string
	VerificationURL string
	Status          Status
	Message         string
	ExpiresAt       time.Time
	deviceCode      string
	grant           DeviceGrant
	interval        time.Duration
	cancel          context.CancelFunc
	config          Config
	HTTPClient      *http.Client
}

// setStatus records a transition. Once a flow has reached a terminal state it is
// immutable: a cancel landing while a poll is mid-flight must not let the
// arriving token overwrite "cancelled" with "successful".
func (f *Flow) setStatus(status Status, message string) {
	f.mu.Lock()
	if f.finished {
		f.mu.Unlock()
		return
	}
	f.Status = status
	f.Message = message
	f.mu.Unlock()
}

// Snapshot is a copy of the mutable state, safe to read from another goroutine.
type Snapshot struct {
	ID              string
	ProviderID      string
	UserCode        string
	VerificationURL string
	Status          Status
	Message         string
	ExpiresAt       time.Time
}

// Snapshot returns the flow's current state.
func (f *Flow) Snapshot() Snapshot {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return Snapshot{
		ID:              f.ID,
		ProviderID:      f.ProviderID,
		UserCode:        f.UserCode,
		VerificationURL: f.VerificationURL,
		Status:          f.Status,
		Message:         f.Message,
		ExpiresAt:       f.ExpiresAt,
	}
}

// OnComplete receives each terminal state exactly once. It is called outside
// every lock, so it may call back into the Manager.
type OnComplete func(Snapshot)

// Manager runs device logins for one provider.
type Manager struct {
	mu         sync.Mutex
	config     Config
	flows      map[string]*Flow
	onComplete OnComplete
	onToken    OnToken
	nextID     int
}

// NewManager returns a Manager for one provider's device login.
func NewManager(config Config) *Manager {
	return &Manager{config: config, flows: map[string]*Flow{}}
}

// SetOnComplete registers the terminal-state callback.
func (m *Manager) SetOnComplete(fn OnComplete) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onComplete = fn
}

// Config returns the provider configuration this manager was built with.
func (m *Manager) Config() Config { return m.config }

func (m *Manager) client() *http.Client {
	if m.config.HTTPClient != nil {
		return m.config.HTTPClient
	}
	return httppool.With(20 * time.Second)
}

func (m *Manager) now() time.Time {
	if m.config.Now != nil {
		return m.config.Now()
	}
	return time.Now()
}

// Start begins a device login and polls in the background until it reaches a
// terminal state or expires.
func (m *Manager) Start(ctx context.Context) (*Flow, error) {
	grant, err := m.mint(ctx)
	if err != nil {
		return nil, err
	}
	flowCtx, cancel := context.WithCancel(context.Background())
	// Detached from ctx on purpose: a device login outlives the tap that started
	// it, because the user still has to approve the code in a browser. Cancelling
	// on the request context would abandon the login the moment the HTTP handler
	// returned.
	_ = ctx

	interval := grant.Interval
	if m.config.PollIntervalOverride > 0 {
		interval = m.config.PollIntervalOverride
	} else {
		if interval <= 0 {
			interval = DefaultInterval
		}
		if interval < MinInterval {
			interval = MinInterval
		}
	}
	timeout := DefaultFlowTimeout
	if !grant.ExpiresAt.IsZero() {
		timeout = time.Until(grant.ExpiresAt)
		if timeout <= 0 {
			timeout = DefaultFlowTimeout
		}
	}

	m.mu.Lock()
	m.nextID++
	id := fmt.Sprintf("%s-%d-%d", m.config.ProviderID, m.now().Unix(), m.nextID)
	m.mu.Unlock()

	flow := &Flow{
		ID:              id,
		ProviderID:      m.config.ProviderID,
		UserCode:        grant.UserCode,
		VerificationURL: grant.VerificationURL,
		Status:          StatusPending,
		deviceCode:      grant.DeviceCode,
		grant:           grant,
		interval:        interval,
		ExpiresAt:       m.now().Add(timeout),
		cancel:          cancel,
		config:          m.config,
		HTTPClient:      m.client(),
	}

	m.mu.Lock()
	m.flows[id] = flow
	m.mu.Unlock()

	go m.poll(flowCtx, flow)
	return flow, nil
}

// mint obtains the device grant, through the provider override when one is
// supplied and through the standard request otherwise.
func (m *Manager) mint(ctx context.Context) (DeviceGrant, error) {
	if m.config.DeviceRequestOverride != nil {
		return m.config.DeviceRequestOverride(ctx, m.client())
	}
	device, err := m.requestDeviceCode(ctx)
	if err != nil {
		return DeviceGrant{}, err
	}
	dialect := m.config.Dialect.withDefaults()
	grant := DeviceGrant{
		DeviceCode:      device.DeviceCode,
		UserCode:        device.UserCode,
		VerificationURL: firstNonEmptyString(device.VerificationURIComplete, device.VerificationURI),
		Interval:        time.Duration(device.Interval) * time.Second,
	}
	if device.ExpiresAtMS > 0 {
		grant.ExpiresAt = time.UnixMilli(device.ExpiresAtMS)
	} else if device.ExpiresIn > 0 {
		grant.ExpiresAt = m.now().Add(time.Duration(device.ExpiresIn) * time.Second)
	}
	// ExpiryAbsoluteMilliseconds marks the raw field as an absolute timestamp, and
	// durationSeconds already read it as seconds; the timestamp, not the duration,
	// is what the grant carries.
	if dialect.ExpiryAbsoluteMilliseconds && grant.ExpiresAt.IsZero() {
		grant.ExpiresAt = time.Now()
	}
	return grant, nil
}

// firstNonEmptyString returns the first argument that is not empty.
func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// Check returns a live flow. A flow that has already finished is not live, which
// is why completion is reported by callback and not discovered by polling.
func (m *Manager) Check(flowID string) (*Flow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	flow, ok := m.flows[flowID]
	if !ok {
		return nil, fmt.Errorf("no such login flow %q", flowID)
	}
	return flow, nil
}

// ListFlows returns every flow this manager knows about.
func (m *Manager) ListFlows() []*Flow {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Flow, 0, len(m.flows))
	for _, flow := range m.flows {
		out = append(out, flow)
	}
	return out
}

// Cancel stops a login the user abandoned.
func (m *Manager) Cancel(flowID string) error {
	flow, err := m.Check(flowID)
	if err != nil {
		return err
	}
	flow.cancel()
	m.finish(flow, StatusCanceled, "Login cancelled")
	return nil
}

func (m *Manager) finish(flow *Flow, status Status, message string) {
	flow.mu.Lock()
	if flow.finished {
		flow.mu.Unlock()
		return
	}
	flow.finished = true
	flow.Status = status
	flow.Message = message
	flow.mu.Unlock()

	m.mu.Lock()
	onComplete := m.onComplete
	m.mu.Unlock()
	if onComplete == nil {
		return
	}
	onComplete(flow.Snapshot())
}

func (m *Manager) poll(ctx context.Context, flow *Flow) {
	dialect := m.config.Dialect.withDefaults()
	for {
		if m.now().After(flow.ExpiresAt) {
			flow.setStatus(StatusFailed, "Authorization expired")
			m.finish(flow, StatusFailed, "Authorization expired")
			return
		}
		token, err := m.pollOnce(ctx, flow)
		if err == nil {
			m.succeed(flow, token)
			return
		}
		var pending *PollError
		if !errors.As(err, &pending) {
			flow.setStatus(StatusFailed, err.Error())
			m.finish(flow, StatusFailed, err.Error())
			return
		}
		switch pending.Code {
		case "authorization_pending":
			// Keep waiting.
		case dialect.PendingCode:
			// A provider may answer "not yet" with a code of its own. OpenAI's
			// Codex does, and without this the login fails while the user is
			// still mid-approval.
		case "slow_down":
			flow.mu.Lock()
			flow.interval += SlowDownIncrement
			flow.mu.Unlock()
		default:
			flow.setStatus(StatusFailed, pending.Message)
			m.finish(flow, StatusFailed, pending.Message)
			return
		}
		flow.mu.RLock()
		wait := flow.interval
		flow.mu.RUnlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// OnToken receives a successful token so the caller can persist it. Without this
// the login would report success and then have nowhere to put the credential.
type OnToken func(flowID string, token Token) error

// SetOnToken registers the persist hook.
func (m *Manager) SetOnToken(fn OnToken) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onToken = fn
}

func (m *Manager) succeed(flow *Flow, token Token) {
	if token.AccessToken == "" {
		msg := "Token response did not include access_token"
		flow.setStatus(StatusFailed, msg)
		m.finish(flow, StatusFailed, msg)
		return
	}
	// A grant without a refresh token works until it expires and never again. One
	// provider issues both halves and the rest of this file assumes them, so a
	// response missing the refresh token is a failed login, not a degraded one.
	if m.config.Dialect.RequireRefreshToken && token.RefreshToken == "" {
		msg := "Token response did not include refresh_token"
		flow.setStatus(StatusFailed, msg)
		m.finish(flow, StatusFailed, msg)
		return
	}
	m.mu.Lock()
	onToken := m.onToken
	m.mu.Unlock()
	if onToken != nil {
		if err := onToken(flow.ID, token); err != nil {
			msg := "Could not save login: " + err.Error()
			flow.setStatus(StatusFailed, msg)
			m.finish(flow, StatusFailed, msg)
			return
		}
	}
	flow.setStatus(StatusSucceeded, "Login successful")
	m.finish(flow, StatusSucceeded, "Login successful")
}

type deviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	// ExpiresAtMS is the absolute form of the expiry, for a provider that returns
	// a timestamp rather than a duration.
	ExpiresAtMS int64 `json:"expires_at_ms"`
	Interval    int   `json:"interval"`
}

func (m *Manager) requestDeviceCode(ctx context.Context) (deviceCodeResponse, error) {
	dialect := m.config.Dialect.withDefaults()
	form := url.Values{
		"client_id": {m.config.ClientID},
		"scope":     {m.config.Scope},
	}
	// A provider that requires a PKCE challenge on the device-code request gets
	// one. RFC 8628 has no such field, so without this the request is rejected.
	for key, values := range dialect.ExtraCodeParams {
		form[key] = values
	}
	payload, err := m.postForm(ctx, m.config.Endpoints.DeviceCode, form)
	if err != nil {
		return deviceCodeResponse{}, err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return deviceCodeResponse{}, err
	}
	var device map[string]any
	if err := json.Unmarshal(encoded, &device); err != nil {
		return deviceCodeResponse{}, err
	}
	// The code and the user-visible code are read by name, because a provider is
	// free to call them something other than device_code and one does.
	code, _ := device[dialect.CodeField].(string)
	if code == "" && dialect.FallbackCodeField != "" {
		code, _ = device[dialect.FallbackCodeField].(string)
	}
	userCode, _ := device["user_code"].(string)
	if code == "" || userCode == "" {
		return deviceCodeResponse{}, errors.New("device authorization response is incomplete")
	}
	// The verification URI is what the user actually opens, and it was being
	// dropped: switching the parse to a map kept the code but not the URL, so the
	// login produced a code the user had nowhere to enter. Only a live probe found
	// this, because a stub that happens to include the field still parses.
	result := deviceCodeResponse{DeviceCode: code, UserCode: userCode}
	result.VerificationURI, _ = device["verification_uri"].(string)
	result.VerificationURIComplete, _ = device["verification_uri_complete"].(string)
	// The interval is a duration in seconds everywhere except one provider, which
	// returns milliseconds. Reading 3000 as seconds is a fifty minute poll.
	result.Interval = int(durationSeconds(device["interval"], dialect.IntervalIsMilliseconds))
	// The expiry is a duration in seconds everywhere except one provider, which
	// returns an absolute epoch timestamp in milliseconds. Read as seconds it is
	// the year 58709, which never expires; read as milliseconds it is 1970.
	if raw, ok := device[dialect.ExpiryField]; ok {
		result.ExpiresIn = int(durationSeconds(raw, dialect.IntervalIsMilliseconds))
		if dialect.ExpiryAbsoluteMilliseconds {
			result.ExpiresAtMS = int64(numberOf(raw))
		}
	}
	return result, nil
}

// durationSeconds converts a JSON number of seconds or milliseconds to seconds.
func durationSeconds(raw any, milliseconds bool) float64 {
	value := numberOf(raw)
	if milliseconds {
		return value / 1000
	}
	return value
}

func numberOf(raw any) float64 {
	switch value := raw.(type) {
	case float64:
		return value
	case string:
		var parsed float64
		if _, err := fmt.Sscan(value, &parsed); err == nil {
			return parsed
		}
	}
	return 0
}

// pollOnce asks once whether the grant was approved, through the provider
// override when one is supplied and through the standard token request otherwise.
func (m *Manager) pollOnce(ctx context.Context, flow *Flow) (Token, error) {
	if m.config.DevicePollOverride != nil {
		return m.config.DevicePollOverride(ctx, flow.grant)
	}
	return m.pollToken(ctx, flow.deviceCode)
}

func (m *Manager) pollToken(ctx context.Context, deviceCode string) (Token, error) {
	dialect := m.config.Dialect.withDefaults()
	form := url.Values{
		"grant_type":      {dialect.GrantType},
		"client_id":       {m.config.ClientID},
		dialect.CodeField: {deviceCode},
	}
	for key, values := range dialect.ExtraTokenParams {
		form[key] = values
	}
	payload, err := m.postForm(ctx, m.config.Endpoints.Token, form)
	if err != nil {
		return Token{}, err
	}
	// A 200 can still mean "not yet" or "denied". Reading it as a token response
	// makes the login report success and then fail on the missing access token,
	// which is the worst possible outcome: it looks like the provider is broken.
	if wait := dialect.pending(payload); wait != nil {
		return Token{}, wait
	}
	return m.tokenFromPayload(payload), nil
}

// Refresh exchanges a refresh token for a new access token.
func (m *Manager) Refresh(ctx context.Context, refreshToken string) (Token, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return Token{}, errors.New("no refresh token stored")
	}
	dialect := m.config.Dialect.withDefaults()
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {m.config.ClientID},
		"refresh_token": {refreshToken},
	}
	// The scope is optional in RFC 6749 but sent here: MiniMax's agent product
	// sends it on all three requests, and a refresh that omits it is asking for a
	// narrower grant than the one it is renewing.
	if scope := strings.TrimSpace(m.config.Scope); scope != "" {
		form.Set("scope", scope)
	}
	for key, values := range dialect.ExtraRefreshParams {
		for _, value := range values {
			form.Add(key, value)
		}
	}
	payload, err := m.postForm(ctx, m.config.Endpoints.Token, form)
	if err != nil {
		return Token{}, err
	}
	if wait := dialect.pending(payload); wait != nil {
		return Token{}, wait
	}
	return m.tokenFromPayload(payload), nil
}

// tokenFromPayload reads a token response under the provider's own field names.
func (m *Manager) tokenFromPayload(payload map[string]any) Token {
	dialect := m.config.Dialect.withDefaults()
	token := Token{Raw: payload}
	token.AccessToken, _ = payload["access_token"].(string)
	token.RefreshToken, _ = payload["refresh_token"].(string)
	token.TokenType, _ = payload["token_type"].(string)
	token.Scope, _ = payload["scope"].(string)
	now := m.now()
	if raw, ok := payload[dialect.ExpiryField]; ok {
		if dialect.ExpiryAbsoluteMilliseconds {
			if ms := int64(numberOf(raw)); ms > 0 {
				token.ExpiresAt = time.UnixMilli(ms)
			}
		} else if seconds := numberOf(raw); seconds > 0 {
			token.ExpiresAt = now.Add(time.Duration(seconds) * time.Second)
		}
	}
	return token
}

func (m *Manager) postForm(ctx context.Context, endpoint string, form url.Values) (map[string]any, error) {
	if err := validateEndpoint(endpoint); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := httppool.NoRedirect(m.client()).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, MaxResponseBytes))
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			return nil, errors.New("authorization endpoint returned invalid JSON")
		}
		return nil, fmt.Errorf("authorization endpoint returned HTTP %d", response.StatusCode)
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return payload, nil
	}
	code, description := "", ""
	if m.config.ErrorFromResponse != nil {
		code, description = m.config.ErrorFromResponse(response.StatusCode, payload)
	} else {
		code, _ = payload["error"].(string)
		description, _ = payload["error_description"].(string)
	}
	if code == "" {
		code = "http_error"
	}
	if description == "" {
		description = fmt.Sprintf("authorization failed with HTTP %d", response.StatusCode)
	}
	return nil, &PollError{Code: code, Message: description, Status: response.StatusCode}
}

// validateEndpoint refuses anything that is not HTTPS with a host.
//
// A token endpoint receives a client id and, on refresh, a refresh token. Being
// handed one over plain HTTP, or with no host at all, is a configuration error
// worth failing on rather than sending a credential anyway.
func validateEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return errors.New("refusing non-HTTPS authorization endpoint")
	}
	return nil
}
