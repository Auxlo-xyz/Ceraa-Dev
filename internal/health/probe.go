package health

import (
	"context"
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
			return StatusUnhealthy, "Codex sign-in problem: " + err.Error()
		}
		if strings.TrimSpace(token) == "" {
			return StatusUnhealthy, "Codex is not signed in. Sign in again."
		}
		return StatusHealthy, "signed in to Codex" + codexExpirySuffix()
	case llm.HermesSubscription:
		if _, err := hermesauth.NewStore().Resolve(ctx, provider.HermesProvider); err != nil {
			return StatusUnhealthy, "Hermes sign-in problem: " + err.Error()
		}
		return StatusHealthy, "signed in to Hermes as " + provider.HermesProvider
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
			return StatusUnhealthy, "OpenCode sign-in problem: " + err.Error()
		}
		detail := "signed in to OpenCode Zen"
		if credential.FreeTier {
			detail = "using the OpenCode Zen free tier (no key saved; a key from opencode.ai gives you more models)"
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
			return StatusUnhealthy, "DeepSeek is not signed in. Sign in again."
		}
		return StatusHealthy, "signed in to DeepSeek"
	case llm.WorkBuddySubscription:
		// Presence, not proof: the token refreshes on use, and a probe
		// does not spend a chat turn to test it. Authenticated also
		// catches a stored token past its expiry, which a bare presence
		// check would not.
		if !buddyauth.NewWorkBuddyManager().Authenticated() {
			return StatusUnhealthy, "WorkBuddy is not signed in. Sign in again."
		}
		return StatusHealthy, "signed in to WorkBuddy, and it has not run out"
	}
	return StatusInfo, "I cannot check the " + provider.Subscription + " sign-in from here, so this only says it is set up"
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
	return ", good until " + time.Unix(seconds, 0).Local().Format("Mon 2 Jan, 15:04")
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
		return false, "cannot reach the provider: " + err.Error()
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, "that provider address does not look right, nothing answered there"
	case resp.StatusCode >= 200 && resp.StatusCode < 500:
		return true, "the provider answered"
	default:
		return false, "the provider answered with a problem"
	}
}
