package hermesauth

import (
	"ceraa/internal/httppool"
	"ceraa/internal/oauthdevice"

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

const deviceCodeGrantType = "urn:ietf:params:oauth:grant-type:device_code"

// now is a seam so a test can advance the clock instead of waiting out a
// device code's lifetime.
var now = time.Now

// LoginFlow wraps the shared device flow (internal/oauthdevice) and renders it
// in Hermes's own words for the chat. The flow's loop, registry, cadence and
// terminal reporting are the shared manager's; this package keeps only what is
// genuinely Hermes's: the portal endpoints with their WAF headers, the
// credential shape they produce, and the chat presentation.
type LoginFlow struct {
	of *oauthdevice.Flow

	// ID, UserCode and VerificationURL are filled from the mint at Start, so
	// callers holding the flow can read them without a snapshot round-trip.
	ID              string
	UserCode        string
	VerificationURL string
}

// StatusSnapshot returns the flow's status, message and user code.
//
// The shared manager's pending state maps back to the "waiting" the Telegram
// handlers have always seen, and a cancelled flow reads as failed with the
// cancel message, which is what the bespoke loop reported.
func (f *LoginFlow) StatusSnapshot() (Status, string, string) {
	snap := f.of.Snapshot()
	switch snap.Status {
	case oauthdevice.StatusPending:
		return StatusWaiting, firstNonEmpty(snap.Message, "Waiting for browser approval"), snap.UserCode
	case oauthdevice.StatusCanceled:
		return StatusFailed, "Login cancelled", snap.UserCode
	case oauthdevice.StatusSucceeded:
		return StatusSucceeded, firstNonEmpty(snap.Message, "Login successful"), snap.UserCode
	default:
		return StatusFailed, snap.Message, snap.UserCode
	}
}

func (f *LoginFlow) ResultMessage() string {
	status, _, userCode := f.StatusSnapshot()
	switch status {
	case StatusSucceeded:
		return "✅ Signed in to Hermes. It is ready to use."
	case StatusFailed:
		return "❌ That Hermes sign-in did not work. Nothing was saved. Try again from Provider."
	default:
		return fmt.Sprintf("🔐 Hermes Device Login\n\n1. Open: %s\n2. Enter code: <code>%s</code>\n3. Approve in the browser, then tap Check Login Status", f.VerificationURL, userCode)
	}
}

func (f *LoginFlow) InlineKeyboardJSON() ([]byte, error) {
	snap := f.of.Snapshot()
	return json.Marshal(map[string]any{"inline_keyboard": [][]map[string]string{
		{{"text": "🔗 Open Authorization URL", "url": snap.VerificationURL}},
		{{"text": "✓ Check Login Status", "callback_data": "hermes:check:" + snap.ID}, {"text": "✗ Cancel", "callback_data": "hermes:cancel:" + snap.ID}},
	}})
}

// TerminalState is a login outcome delivered to a SetOnComplete subscriber.
//
// A device login has to finish on its own: the user approves the code in a
// browser, and a callback is the only way the bot learns about it. Polling
// ListFlows is not a substitute, because a finished flow either has already been
// reaped or reports only a bare status with nothing tying it to a chat.
type TerminalState struct {
	FlowID   string
	Provider string
	Status   Status
	Message  string
}

// Status is the shared device-login vocabulary, aliased not copied.
// Waiting is Hermes's presentation word for pending.
type Status = oauthdevice.Status

const (
	StatusWaiting   Status = "waiting"
	StatusPending          = oauthdevice.StatusPending
	StatusSucceeded        = oauthdevice.StatusSucceeded
	StatusFailed           = oauthdevice.StatusFailed
	StatusCanceled         = oauthdevice.StatusCanceled
)

type LoginManager struct {
	mu         sync.Mutex
	store      *Store
	oauth      *oauthdevice.Manager
	onComplete func(TerminalState)
}

func NewLoginManager(store *Store) *LoginManager {
	if store == nil {
		store = NewStore()
	}
	return &LoginManager{store: store}
}

// Start mints a user code and begins polling for approval in the background.
//
// It returns as soon as the code is minted, which is the whole point: the user
// needs the code before they can do anything, and the approval takes minutes.
// Only the Nous portal has a native login; every other Hermes provider signs in
// through its own paste-back flow.
func (m *LoginManager) Start(ctx context.Context, providerID string) (*LoginFlow, error) {
	providerID = normalizeProvider(providerID)
	if providerID != "nous" {
		return nil, fmt.Errorf("native login is not implemented for hermes provider %q", providerID)
	}
	oauth, err := m.deviceManager().Start(ctx)
	if err != nil {
		return nil, err
	}
	snap := oauth.Snapshot()
	return &LoginFlow{of: oauth, ID: snap.ID, UserCode: snap.UserCode, VerificationURL: snap.VerificationURL}, nil
}

// deviceManager builds, once, the shared manager that runs the flow, with the
// portal's two stages as hooks. Both hooks read the portal base URL at call
// time, so a portal override in the store is honored without rebuilding.
func (m *LoginManager) deviceManager() *oauthdevice.Manager {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.oauth == nil {
		s := m.store
		portal := func() string { return firstNonEmpty(s.PortalURL, defaultNousPortalURL) }
		m.oauth = oauthdevice.NewManager(oauthdevice.Config{
			ProviderID: "hermes",
			ClientID:   defaultNousClientID,
			Scope:      "inference:invoke",
			Endpoints: oauthdevice.Endpoints{
				DeviceCode: portal() + "/api/oauth/device/code",
				Token:      portal() + "/api/oauth/token",
			},
			HTTPClient: s.HTTPClient,
			Now:        func() time.Time { return now() },
			// The portal's token responses always carry a refresh token; one
			// missing is a failed login, not a degraded one.
			Dialect: oauthdevice.Dialect{RequireRefreshToken: true},
			// Both stages are provider hooks because the portal calls go out
			// with the WAF headers in postDeviceJSON; the shared manager's own
			// posts have no way to set them.
			DeviceRequestOverride: func(ctx context.Context, _ *http.Client) (oauthdevice.DeviceGrant, error) {
				requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				device, err := s.requestDeviceCode(requestCtx, portal())
				if err != nil {
					return oauthdevice.DeviceGrant{}, err
				}
				return oauthdevice.DeviceGrant{
					DeviceCode:      device.DeviceCode,
					UserCode:        device.UserCode,
					VerificationURL: firstNonEmpty(device.VerificationURIComplete, device.VerificationURI),
					ExpiresAt:       now().Add(time.Duration(device.ExpiresIn) * time.Second),
					Interval:        time.Duration(max(device.Interval, 1)) * time.Second,
				}, nil
			},
			DevicePollOverride: func(ctx context.Context, grant oauthdevice.DeviceGrant) (oauthdevice.Token, error) {
				payload, err := s.pollDeviceToken(ctx, portal(), defaultNousClientID, grant.DeviceCode)
				if err != nil {
					var pending *devicePollError
					if errors.As(err, &pending) {
						return oauthdevice.Token{}, &oauthdevice.PollError{Code: pending.Code, Message: pending.Message}
					}
					return oauthdevice.Token{}, err
				}
				return oauthdevice.Token{
					AccessToken:  strings.TrimSpace(payloadString(payload, "access_token")),
					RefreshToken: strings.TrimSpace(payloadString(payload, "refresh_token")),
					TokenType:    firstNonEmpty(payloadString(payload, "token_type"), "Bearer"),
					ExpiresAt:    expiryFromPayload(payload),
					Raw:          payload,
				}, nil
			},
		})
		m.oauth.SetOnToken(m.saveFromToken)
		m.oauth.SetOnComplete(m.deliverTerminal)
	}
	return m.oauth
}

// saveFromToken persists the credential the portal minted. The shared manager
// calls it once per successful flow, after checking the access and refresh
// tokens are both present, and treats its error as "Could not save login: …".
func (m *LoginManager) saveFromToken(_ string, token oauthdevice.Token) error {
	payload := token.Raw
	credential := Credential{
		Provider:      "nous",
		AccessToken:   token.AccessToken,
		RefreshToken:  token.RefreshToken,
		BaseURL:       boundInferenceURL("nous", payloadString(payload, "inference_base_url")),
		PortalBaseURL: firstNonEmpty(m.store.PortalURL, defaultNousPortalURL),
		ClientID:      defaultNousClientID,
		TokenType:     firstNonEmpty(token.TokenType, "Bearer"),
		ExpiresAt:     token.ExpiresAt,
		Source:        "ceraa-native",
	}
	if credential.ExpiresAt.IsZero() {
		credential.ExpiresAt = nativeCredentialExpiry(credential)
	}
	return m.store.saveNative(credential)
}

// deliverTerminal maps the shared manager's terminal snapshot onto the
// TerminalState the Telegram handlers have always received. Every flow this
// manager starts is a Nous login, so the provider is "nous".
func (m *LoginManager) deliverTerminal(snap oauthdevice.Snapshot) {
	m.mu.Lock()
	fn := m.onComplete
	m.mu.Unlock()
	if fn == nil {
		return
	}
	fn(TerminalState{FlowID: snap.ID, Provider: "nous", Status: snap.Status, Message: snap.Message})
}

// SetOnComplete registers a callback invoked once when a flow reaches a terminal
// state: succeeded, failed or cancelled.
//
// A caller that needs to know how a login ended must use this. Check can only
// observe a flow that is still live, so it can never report the outcome of one
// that has already finished.
func (m *LoginManager) SetOnComplete(fn func(TerminalState)) {
	m.mu.Lock()
	m.onComplete = fn
	m.mu.Unlock()
	// Make sure the wiring exists even when no flow has started yet.
	_ = m.deviceManager()
}

// Check returns the flow with this id, finished flows included, so the check
// button can render a login's final state on a second tap.
func (m *LoginManager) Check(flowID string) (*LoginFlow, error) {
	oauth, err := m.deviceManager().Check(flowID)
	if err != nil {
		return nil, fmt.Errorf("login flow %q not found", flowID)
	}
	return loginFlowFromOAuth(oauth), nil
}

// loginFlowFromOAuth copies the snapshot fields callers render. Check and
// ListFlows used to return a bare wrapper, so the Mini App sheet received a
// user code with an empty verification URL and could not show the sign-in
// page link that Start had already minted.
func loginFlowFromOAuth(oauth *oauthdevice.Flow) *LoginFlow {
	snap := oauth.Snapshot()
	return &LoginFlow{of: oauth, ID: snap.ID, UserCode: snap.UserCode, VerificationURL: snap.VerificationURL}
}

// Cancel stops a flow the user abandoned. The shared manager marks it cancelled
// exactly once, so a second tap is safe.
func (m *LoginManager) Cancel(flowID string) error {
	return m.deviceManager().Cancel(flowID)
}

func (m *LoginManager) ListFlows() []*LoginFlow {
	var flows []*LoginFlow
	for _, oauth := range m.deviceManager().ListFlows() {
		flows = append(flows, loginFlowFromOAuth(oauth))
	}
	return flows
}

type deviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

type devicePollError struct {
	Code    string
	Message string
}

func (e *devicePollError) Error() string {
	return e.Message
}

// payloadString reads a string out of a decoded JSON body.
func payloadString(payload map[string]any, key string) string {
	value, _ := payload[key].(string)
	return value
}

func (s *Store) requestDeviceCode(ctx context.Context, portalBaseURL string) (deviceCodeResponse, error) {
	form := url.Values{"client_id": {defaultNousClientID}, "scope": {"inference:invoke"}}
	payload, err := s.postDeviceJSON(ctx, portalBaseURL+"/api/oauth/device/code", form)
	if err != nil {
		return deviceCodeResponse{}, err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return deviceCodeResponse{}, err
	}
	var device deviceCodeResponse
	if err := json.Unmarshal(encoded, &device); err != nil {
		return deviceCodeResponse{}, err
	}
	if device.DeviceCode == "" || device.UserCode == "" || device.ExpiresIn <= 0 {
		return deviceCodeResponse{}, errors.New("device authorization response is incomplete")
	}
	return device, nil
}

func (s *Store) pollDeviceToken(ctx context.Context, portalBaseURL, clientID, deviceCode string) (map[string]any, error) {
	form := url.Values{"grant_type": {deviceCodeGrantType}, "client_id": {clientID}, "device_code": {deviceCode}}
	return s.postDeviceJSON(ctx, portalBaseURL+"/api/oauth/token", form)
}

func (s *Store) postDeviceJSON(ctx context.Context, endpoint string, form url.Values) (map[string]any, error) {
	if err := validateTokenEndpoint(endpoint); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	// The portal sits behind the same WAF as the inference endpoint, so an
	// authorization call goes out with the same client identity rather than
	// relying on that host happening to be less strict today.
	request.Header.Set(HeaderUserAgent, ClientUserAgent)
	client := s.HTTPClient
	if client == nil {
		client = httppool.With(20 * time.Second)
	}
	response, err := httppool.NoRedirect(client).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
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
	code, _ := payload["error"].(string)
	description, _ := payload["error_description"].(string)
	if code == "authorization_pending" || code == "slow_down" {
		return nil, &devicePollError{Code: code, Message: code}
	}
	if response.StatusCode >= 500 || response.StatusCode == http.StatusTooManyRequests {
		return nil, &devicePollError{Code: "temporarily_unavailable", Message: fmt.Sprintf("authorization endpoint returned HTTP %d", response.StatusCode)}
	}
	if description == "" {
		description = fmt.Sprintf("authorization failed with HTTP %d", response.StatusCode)
	}
	return nil, &devicePollError{Code: code, Message: description}
}
