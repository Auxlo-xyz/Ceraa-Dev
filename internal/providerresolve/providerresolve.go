// Package providerresolve is the one place a subscription provider profile
// becomes a transport-ready llm.ProviderConfig. The CLI, the TUI, the Telegram
// and the MiniApp preview asks it the same question
// and get the same answer, so the surfaces cannot drift apart about which
// transport a provider rides on or which account a credential comes from.
//
// It exists because the same ten-case switch used to live in three files and
// disagree with itself: the TUI had no gemini case, the CLI agent had neither
// gemini nor workbuddy, and the bridge default skipped the Messages-transport
// check the other two carried. A provider that worked on one surface 401'd or
// 404'd on another, and nobody could tell which copy was right.
package providerresolve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"ceraa/harness/llm"
	"ceraa/internal/buddyauth"
	"ceraa/internal/claudeauth"
	"ceraa/internal/clineauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/config"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/geminiauth"
	"ceraa/internal/hermesauth"
	"ceraa/internal/logger"
	"ceraa/internal/minimaxauth"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/xaiauth"
)

// NewResolver returns a resolver closure for one surface run. sessionID names
// the surface's session, which rides into the headers a provider's gateway
// correlates requests by (Cline, OpenCode).
//
// The closure owns one codex token manager for its lifetime: the manager
// holds the in-flight login flows and the refresh lock, so a per-request
// instance would let two refreshes race and revoke each other's rotated
// token. Hold the resolver where the surface used to hold its old one.
func NewResolver(sessionID string) func(ctx context.Context, provider config.LLMProvider) (llm.ProviderConfig, error) {
	codexTokens := codexauth.NewManager()
	return func(ctx context.Context, provider config.LLMProvider) (llm.ProviderConfig, error) {
		model := llm.FromProvider(provider.URL, provider.APIKey, provider.Model)
		model.PromptCacheMode = provider.PromptCacheMode
		model.PromptCacheTTL = provider.PromptCacheTTL
		model.ServiceTier = provider.ServiceTier
		switch provider.Subscription {
		case llm.CodexSubscription:
			// The credential comes from the encrypted store, not the profile, and
			// the transport refuses to run without it.
			base, err := boundSubscriptionBase("Codex", provider.URL, llm.CodexBaseURL, "chatgpt.com")
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			model.BaseURL = base
			model.CodexNative = true
			model.CodexTokens = codexTokens
			return model, nil
		case llm.XAISubscription:
			// The credential comes from the encrypted store, not the profile. Without
			// this case the provider fell through to the default, which reads an API
			// key from the profile, found none, and sent an unauthenticated request.
			credential, err := xaiauth.Resolve(ctx, nil)
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			base, err := boundSubscriptionBase("xAI", credential.BaseURL, llm.XaiBaseURL, "api.x.ai")
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			model.BaseURL = base
			model.APIKey = credential.AccessToken
			model.XaiNative = true
			model.XaiTokens = xaiauth.NewTokenSource()
			return model, nil
		case llm.MiniMaxSubscription:
			credential, err := minimaxauth.Resolve(ctx, minimaxauth.NewStore(MiniMaxRegion(provider)))
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			// Host and header come from the grant, not the stored profile: the
			// agent token is accepted only by the agent backend, and a profile
			// left on the platform URL signs in correctly and then 401s on every
			// request asking for an API secret key this login cannot have.
			model.BaseURL = minimaxauth.BaseURLFor(credential.Region)
			model.MessagesAuthStyle = minimaxauth.MessagesAuthFor(credential.Region)
			model.APIKey = credential.AccessToken
			// Served by the Messages API, so it needs the Anthropic transport.
			model.AnthropicNative = true
			model.AnthropicTokens = minimaxauth.NewTokenSource(credential.Region)
			return model, nil
		case llm.DeepSeekSubscription:
			if !deepseekauth.SignedIn() {
				return llm.ProviderConfig{}, fmt.Errorf("DeepSeek account is not signed in: sign in from the provider menu first")
			}
			// Host and header are fixed, not per-region: one account system,
			// one inference origin, one grant.
			model.BaseURL = llm.DeepSeekBaseURL
			model.MessagesAuthStyle = llm.DeepSeekMessagesAuth
			model.AnthropicNative = true
			model.AnthropicTokens = deepseekauth.NewTokenSource()
			return model, nil
		case llm.ClaudeSubscription:
			if !claudeauth.SignedIn() {
				return llm.ProviderConfig{}, fmt.Errorf("Claude account is not signed in: sign in from the provider menu first")
			}
			// Native endpoint, Bearer plus the OAuth beta pair. The grant is
			// accepted only at the inference origin.
			model.BaseURL = llm.ClaudeBaseURL
			model.MessagesAuthStyle = llm.ClaudeMessagesAuth
			model.AnthropicNative = true
			model.AnthropicTokens = claudeauth.NewTokenSource()
			return model, nil
		case llm.ClineSubscription:
			credential, err := clineauth.Resolve(ctx, nil)
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			base, err := boundSubscriptionBase("Cline", provider.URL, llm.ClineGatewayBase, "api.cline.bot")
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			model.BaseURL = base
			model.APIKey = credential.APIKey()
			// The gateway answers 401 without this header set, and Go's default
			// "Go-http-client/1.1" was being sent. A profile's own headers win, so
			// someone who has set them deliberately is not overridden.
			if len(model.ExtraHeaders) == 0 || !clineauth.HasClineHeaders(model.ExtraHeaders) {
				model.ExtraHeaders = clineauth.RequestHeaders(sessionID)
			}
			return model, nil
		case llm.OpenCodeSubscription:
			credential, err := opencodeauth.CredentialFor(ctx, provider.APIKey)
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			logger.Info(fmt.Sprintf("opencode credential resolved source=%s %s", func() string {
				if strings.TrimSpace(provider.APIKey) != "" {
					return "profile"
				}
				return "ceraa_opencode"
			}(), debugTag(credential.APIKey)))
			// Zen is OpenAI-compatible, so it needs no transport of its own.
			resolved := opencodeauth.ApplyCredential(model, credential, sessionID)
			if _, err := boundSubscriptionBase("OpenCode", resolved.BaseURL, llm.OpenCodeBaseURL, "opencode.ai"); err != nil {
				return llm.ProviderConfig{}, err
			}
			return resolved, nil
		case llm.GeminiSubscription:
			if !geminiauth.SignedIn() {
				return llm.ProviderConfig{}, fmt.Errorf("Gemini account is not signed in: sign in from the provider menu first")
			}
			base, err := boundSubscriptionBase("Gemini", provider.URL, llm.CodeAssistBaseURL,
				"daily-cloudcode-pa.googleapis.com", "daily-cloudcode-pa.sandbox.googleapis.com", "cloudcode-pa.googleapis.com")
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			model.BaseURL = base
			model.CodeAssistNative = true
			model.CodeAssistTokens = geminiauth.NewTokenSource()
			return model, nil
		case llm.WorkBuddySubscription:
			manager := buddyauth.NewWorkBuddyManager()
			if !manager.Authenticated() {
				return llm.ProviderConfig{}, fmt.Errorf("WorkBuddy account is not signed in: sign in from the provider menu first")
			}
			token, err := manager.AccessToken(ctx)
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			base, err := boundSubscriptionBase("WorkBuddy", llm.NormalizeWorkBuddyURL(provider.URL), llm.WorkBuddyBaseURL, "www.workbuddy.ai", "workbuddy.ai")
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			model.BaseURL = base
			model.APIKey = token
			model.ExtraHeaders = llm.WorkBuddyRequestHeaders(provider.Model, manager.UID())
			// The gateway has required the X-Conversation-* trio on every chat
			// since 2026-10-16 and answers 400/11128 without it. The conversation
			// id is derived from the session the client names the request by, and
			// the request and message ids are minted per request, so the func
			// takes the session through rather than freezing anything into the
			// static map.
			model.ExtraHeadersFunc = func(sessionID string) map[string]string {
				return llm.WorkBuddyConversationHeaders(sessionID)
			}
			return model, nil
		case llm.HermesSubscription:
			store := hermesauth.NewStore()
			credential, err := store.Resolve(ctx, provider.HermesProvider)
			if err != nil {
				return llm.ProviderConfig{}, err
			}
			// All three transports are chosen in one place; the two branches that
			// used to live here and in the bridge each refused anything but chat
			// completions, so the same gap existed twice.
			return hermesauth.ApplyCredential(model, credential, store)
		default:
			// A plain profile can still need the Messages transport. Anthropic and
			// MiniMax both serve /v1/messages rather than chat completions, and a
			// profile configured for them with a plain API key would otherwise be
			// sent to the wrong endpoint and 404 on a path that reads as a bad
			// model id. Keyed off the host rather than the profile name so a
			// self-hosted Messages-compatible gateway is picked up too.
			if llm.UsesAnthropicMessages(model.Model, model.BaseURL) {
				model.AnthropicNative = true
			}
			return model, nil
		}
	}
}

// MiniMaxRegion reads the MiniMax region from a profile, defaulting to global.
func MiniMaxRegion(provider config.LLMProvider) minimaxauth.Region {
	if strings.EqualFold(strings.TrimSpace(provider.URL), llm.MiniMaxCNBaseURL) {
		return minimaxauth.RegionCN
	}
	return minimaxauth.RegionGlobal
}

// boundSubscriptionBase binds a subscription credential to its issuer:
// the profile URL is honoured only on the issuer's hosts, over https.
// A profile (or a planted one) naming another host would otherwise
// receive the subscription token and every prompt, and the token's
// issuer never agreed to that. An empty profile URL takes the
// canonical fallback.
func boundSubscriptionBase(name, raw, fallback string, hosts ...string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return "", fmt.Errorf("%s subscription endpoint %q is not an https URL on the issuer; refusing to send the subscription token there", name, raw)
	}
	for _, host := range hosts {
		if strings.EqualFold(parsed.Hostname(), host) {
			return raw, nil
		}
	}
	return "", fmt.Errorf("%s subscription endpoint host %q is not the issuer (%s); refusing to send the subscription token there", name, parsed.Hostname(), strings.Join(hosts, ", "))
}

// firstNonEmpty returns the first non-blank value.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// debugTag renders a credential as a log-safe tag: its rune length and the
// first four sha256 bytes, so a log line can never carry the value. The
// telegram bridge carries the same shape; the consolidation lands with the
// shared redact helpers.
func debugTag(value string) string {
	if value == "" {
		return "empty"
	}
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("len=%d sha256=%s", len([]rune(value)), hex.EncodeToString(sum[:4]))
}
