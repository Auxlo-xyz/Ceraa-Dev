package health

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/buddyauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/config"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/hermesauth"
	"ceraa/internal/httppool"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/secret"
)

// probeTimeout bounds the optional reachability probe. Health collection
// must stay snappy even when the provider hangs.
const probeTimeout = 5 * time.Second

// ProbeProvider is the one provider-usability probe, shared by doctor,
// the health collector and the daemon: a subscription provider is
// checked by resolving its credential, a plain provider by a free GET
// on its models route. It never sends a completion, so it cannot bill
// the account. apiKey is the resolved key for the plain route.
func ProbeProvider(ctx context.Context, provider config.LLMProvider, apiKey string) (Status, string) {
	if llm.IsSubscription(provider.Subscription) {
		return probeSubscriptionCredential(ctx, provider)
	}
	reachable, evidence := probeProviderModels(ctx, provider.URL, apiKey)
	if reachable {
		return StatusHealthy, evidence
	}
	return StatusDegraded, evidence
}

// probeSubscriptionCredential resolves a subscription provider's stored
// token. Resolving rather than merely reading also proves the
// credential is usable: the Codex manager refreshes an expired access
// token against the stored refresh token while doing this, so a
// successful resolve is evidence the login still works. A subscription
// with no credential check here reports info, not a fault: configured
// state is all this probe can prove for it.
func probeSubscriptionCredential(ctx context.Context, provider config.LLMProvider) (Status, string) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	switch provider.Subscription {
	case llm.CodexSubscription:
		token, err := codexauth.AccessToken(ctx)
		if err != nil {
			return StatusUnhealthy, "Codex credential: " + err.Error()
		}
		if strings.TrimSpace(token) == "" {
			return StatusUnhealthy, "Codex credential is empty; sign in again"
		}
		return StatusHealthy, "Codex credential resolves" + codexExpirySuffix()
	case llm.HermesSubscription:
		if _, err := hermesauth.NewStore().Resolve(ctx, provider.HermesProvider); err != nil {
			return StatusUnhealthy, "Hermes credential: " + err.Error()
		}
		return StatusHealthy, "Hermes credential resolves for " + provider.HermesProvider
	case llm.OpenCodeSubscription:
		// A static bearer token, so unlike the OAuth providers there is
		// nothing to refresh and a resolve is a presence check rather
		// than proof the grant still works. Proving the key works would
		// mean a completions call, which bills the account.
		//
		// An absent key is not a failure since the keyless tier: the
		// same route set the CLI itself serves with the "public" bearer
		// resolves by definition, so the check says which grant is in
		// force rather than treating keyless as unresolved.
		credential, err := opencodeauth.CredentialFor(ctx, provider.APIKey)
		if err != nil {
			return StatusUnhealthy, "OpenCode credential: " + err.Error()
		}
		detail := "OpenCode Zen credential resolves"
		if credential.FreeTier {
			detail = "OpenCode Zen free tier resolves (no key stored; a key from opencode.ai widens the catalog)"
		} else if credential.ProjectID != "" {
			detail += " (project " + credential.ProjectID + ")"
		}
		return StatusHealthy, detail
	case llm.DeepSeekSubscription:
		// Presence, not proof: like the OpenCode key there is nothing to
		// refresh, and a live call would bill the account. The run path
		// resolves the grant itself, so this only answers whether a
		// grant is stored at all.
		if !deepseekauth.SignedIn() {
			return StatusUnhealthy, "DeepSeek is not signed in; sign in again"
		}
		return StatusHealthy, "DeepSeek credential present"
	case llm.WorkBuddySubscription:
		// Presence, not proof: the token refreshes on use, and a probe
		// does not spend a chat turn to test it. Authenticated also
		// catches a stored token past its expiry, which a bare presence
		// check would not.
		if !buddyauth.NewWorkBuddyManager().Authenticated() {
			return StatusUnhealthy, "WorkBuddy is not signed in; sign in again"
		}
		return StatusHealthy, "WorkBuddy credential present and unexpired"
	}
	return StatusInfo, "no credential check for subscription provider " + provider.Subscription + "; configured state only"
}

// codexExpirySuffix names the stored expiry, so the check says how much
// runway is left rather than only that a token exists.
func codexExpirySuffix() string {
	raw, err := secret.Get("codex_expires_at")
	if err != nil || raw == "" {
		return ""
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return ""
	}
	return ", valid until " + time.Unix(seconds, 0).UTC().Format(time.RFC3339)
}

// probeProviderModels is the free reachability check: a GET on the
// provider's models route. It never sends a completion, so it cannot
// bill the account. Any answer below 500 proves the endpoint is
// reachable; a 404 on /models means the base path is wrong, which is a
// configuration fault worth naming as unreachable.
func probeProviderModels(ctx context.Context, baseURL, apiKey string) (bool, string) {
	if err := llm.ValidateProviderURL(baseURL); err != nil {
		return false, err.Error()
	}
	probeURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	probeURL = strings.TrimSuffix(probeURL, "/chat/completions")
	if !strings.HasSuffix(probeURL, "/models") {
		probeURL += "/models"
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return false, err.Error()
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if err := llm.ScrubProviderRequest(req); err != nil {
		return false, err.Error()
	}
	resp, err := llm.GuardedProviderClient(httppool.With(probeTimeout)).Do(req)
	if err != nil {
		return false, "cannot reach provider: " + err.Error()
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, "no models route under the base URL (HTTP 404)"
	case resp.StatusCode >= 200 && resp.StatusCode < 500:
		return true, fmt.Sprintf("models route answered (HTTP %d)", resp.StatusCode)
	default:
		return false, fmt.Sprintf("provider returned HTTP %d", resp.StatusCode)
	}
}
