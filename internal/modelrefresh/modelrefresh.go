// Package modelrefresh keeps the subscription model pickers live.
//
// Every subscription provider's picker reads a list baked at build time. The
// lists drift between releases: providers retire ids, rename them, and add new
// ones, and a picker that only ever read the live list would offer a model the
// provider no longer serves, or miss one it now does. This package polls each
// provider's own models endpoint on a timer and hands what it finds to
// llm.SetRefreshedModels, which SubscriptionModels then reads ahead of the
// live list. A provider that cannot be read offers configured/manual entry until a live list arrives.
//
// Only the providers with a real models endpoint register a fetcher. Codex,
// Gemini and WorkBuddy serve no models list on the endpoints their transports
// use, so they offer configured/manual entry; when one of them publishes a
// models path, adding it is one Fetcher entry.
//
// The loop is quiet: one line per provider per pass on stdout, the same shape
// the bot's other watchers log.
package modelrefresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/build"
	"ceraa/internal/claudeauth"
	"ceraa/internal/clineauth"
	"ceraa/internal/codexauth"
	"ceraa/internal/deepseekauth"
	"ceraa/internal/httppool"
	"ceraa/internal/minimaxauth"
	"ceraa/internal/opencodeauth"
	"ceraa/internal/xaiauth"
)

// Fetcher reads one provider's live model list.
//
// SignedIn is checked before Fetch; nil means the endpoint answers without a
// credential (Cline's public catalog, OpenCode's keyless tier), so the list is
// refreshed regardless of account state.
type Fetcher struct {
	Subscription string
	Label        string
	SignedIn     func() bool
	Fetch        func(ctx context.Context) ([]string, error)
}

// Result records one provider's outcome for one pass.
type Result struct {
	Subscription string
	Label        string
	Count        int
	Skipped      bool
	Err          error
}

// DefaultFetchers builds the real provider table against client. One fetcher
// per provider with a models endpoint, in a fixed order so a pass log reads the
// same way every time.
func DefaultFetchers(client *http.Client) []Fetcher {
	return []Fetcher{
		codexFetcher(client),
		claudeFetcher(client),
		deepSeekFetcher(client),
		xaiFetcher(client),
		miniMaxFetcher(client),
		clineFetcher(client),
		openCodeFetcher(client),
		hermesFetcher(client),
	}
}

func codexFetcher(client *http.Client) Fetcher {
	return Fetcher{
		Subscription: llm.CodexSubscription,
		Label:        "codex",
		SignedIn:     codexauth.Authenticated,
		Fetch: func(ctx context.Context) ([]string, error) {
			token, err := codexauth.AccessToken(ctx)
			if err != nil {
				return nil, fmt.Errorf("codex token: %w", err)
			}
			return FetchCodexModels(ctx, client, llm.CodexBaseURL, token, codexauth.AccountID())
		},
	}
}

// CodexClientVersion gates the account model list upstream; override with
// CERAA_CODEX_CLIENT_VERSION when the CLI moves ahead of this pin.
const CodexClientVersion = "0.159.3"

func codexClientVersion() string {
	if v := strings.TrimSpace(os.Getenv("CERAA_CODEX_CLIENT_VERSION")); v != "" {
		return v
	}
	return CodexClientVersion
}

// FetchCodexModels reads the account model list with the identity headers
// the ChatGPT backend requires.
func FetchCodexModels(ctx context.Context, client *http.Client, baseURL, token, accountID string) ([]string, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("codex models: no access token stored")
	}
	if strings.TrimSpace(accountID) == "" {
		return nil, fmt.Errorf("codex models: no ChatGPT account id in stored auth, sign in again")
	}
	url := strings.TrimRight(baseURL, "/") + "/models?client_version=" + codexClientVersion()
	return openAIModelIDs(ctx, client, url, map[string]string{
		"Authorization":      "Bearer " + token,
		"ChatGPT-Account-ID": accountID,
		"originator":         "codex_cli_rs",
		"User-Agent":         "codex_cli_rs/" + codexClientVersion(),
		"version":            codexClientVersion(),
	})
}

func claudeFetcher(client *http.Client) Fetcher {
	return Fetcher{
		Subscription: llm.ClaudeSubscription,
		Label:        "claude",
		SignedIn:     claudeauth.SignedIn,
		Fetch: func(ctx context.Context) ([]string, error) {
			token, err := claudeauth.NewTokenSource().AccessToken(ctx)
			if err != nil {
				return nil, fmt.Errorf("claude token: %w", err)
			}
			return openAIModelIDs(ctx, client, "https://api.anthropic.com/v1/models", map[string]string{
				"Authorization":     "Bearer " + token,
				"anthropic-version": "2023-06-01",
				"anthropic-beta":    llm.ClaudeOAuthBetaHeaders,
			})
		},
	}
}

func deepSeekFetcher(client *http.Client) Fetcher {
	return Fetcher{
		Subscription: llm.DeepSeekSubscription,
		Label:        "deepseek",
		SignedIn:     deepseekauth.SignedIn,
		Fetch: func(ctx context.Context) ([]string, error) {
			token, err := deepseekauth.NewTokenSource().AccessToken(ctx)
			if err != nil {
				return nil, fmt.Errorf("deepseek token: %w", err)
			}
			// The account grant authenticates as x-dsh-auth-token on the
			// chat transports; the models endpoint is served by the
			// OpenAI-compatible side, so both headers go out and either
			// acceptance wins.
			return openAIModelIDs(ctx, client, "https://api.deepseek.com/models", map[string]string{
				"Authorization":    "Bearer " + token,
				"x-dsh-auth-token": token,
			})
		},
	}
}

func xaiFetcher(client *http.Client) Fetcher {
	return Fetcher{
		Subscription: llm.XAISubscription,
		Label:        "xai",
		SignedIn:     xaiauth.SignedIn,
		Fetch: func(ctx context.Context) ([]string, error) {
			token, err := xaiauth.NewTokenSource().AccessToken(ctx)
			if err != nil {
				return nil, fmt.Errorf("xai token: %w", err)
			}
			return openAIModelIDs(ctx, client, "https://api.x.ai/v1/models", map[string]string{
				"Authorization": "Bearer " + token,
			})
		},
	}
}

func miniMaxFetcher(client *http.Client) Fetcher {
	// The bot only ever signs in the global region (menus, webcontrol), so the
	// refresh matches what the picker serves.
	base := strings.TrimRight(llm.MiniMaxBaseURL, "/")
	return Fetcher{
		Subscription: llm.MiniMaxSubscription,
		Label:        "minimax",
		SignedIn:     func() bool { return minimaxauth.SignedIn(minimaxauth.RegionGlobal) },
		Fetch: func(ctx context.Context) ([]string, error) {
			token, err := minimaxauth.NewTokenSource(minimaxauth.RegionGlobal).AccessToken(ctx)
			if err != nil {
				return nil, fmt.Errorf("minimax token: %w", err)
			}
			return openAIModelIDs(ctx, client, base+"/models", map[string]string{
				"Authorization": "Bearer " + token,
			})
		},
	}
}

func clineFetcher(client *http.Client) Fetcher {
	return Fetcher{
		Subscription: llm.ClineSubscription,
		Label:        "cline",
		Fetch: func(ctx context.Context) ([]string, error) {
			catalog, err := clineauth.FetchCatalog(ctx, client)
			if err != nil {
				return nil, err
			}
			ids := make([]string, 0, len(catalog.Free))
			for _, model := range catalog.Free {
				ids = append(ids, model.ID)
			}
			return ids, nil
		},
	}
}

func openCodeFetcher(client *http.Client) Fetcher {
	// CredentialFor always resolves: a keyless grant carries the literal
	// "public" bearer the origin expects, so the models GET works signed out.
	return Fetcher{
		Subscription: llm.OpenCodeSubscription,
		Label:        "opencode",
		Fetch: func(ctx context.Context) ([]string, error) {
			credential, err := opencodeauth.CredentialFor(ctx, "")
			if err != nil {
				return nil, err
			}
			return openAIModelIDs(ctx, client, llm.OpenCodeBaseURL+"/models", map[string]string{
				"Authorization": "Bearer " + credential.APIKey,
			})
		},
	}
}

func hermesFetcher(client *http.Client) Fetcher {
	// The Nous inference endpoint serves its models list publicly (no auth
	// required), so this one fetches signed out, like cline's. Its edge does
	// block the default Go user agent (HTTP 403, proven 2026-11-19), so the
	// fetch carries a ceraa UA.
	return Fetcher{
		Subscription: llm.HermesSubscription,
		Label:        "hermes",
		Fetch: func(ctx context.Context) ([]string, error) {
			return openAIModelIDs(ctx, client, llm.HermesBaseURL+"/models", map[string]string{
				"User-Agent": "ceraa/" + build.Version,
			})
		},
	}
}

// openAIModelIDs reads an OpenAI-shaped models response: {"data":[{"id":...}]}.
// Anthropic's /v1/models answers the same shape, so one parser serves claude,
// deepseek, xai and minimax.
func openAIModelIDs(ctx context.Context, client *http.Client, url string, headers map[string]string) ([]string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	if err := llm.ValidateProviderURL(url); err != nil {
		return nil, err
	}
	response, err := llm.GuardedProviderClient(client).Do(request)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		detail := providerErrorDetail(body)
		if detail != "" {
			return nil, fmt.Errorf("GET %s: HTTP %d: %s", url, response.StatusCode, detail)
		}
		return nil, fmt.Errorf("GET %s: HTTP %d", url, response.StatusCode)
	}
	var payload struct {
		Data []struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		} `json:"data"`
		Models []struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	ids := []string{}
	for _, model := range payload.Data {
		ids = append(ids, firstNonEmpty(model.ID, model.Slug))
	}
	for _, model := range payload.Models {
		ids = append(ids, firstNonEmpty(model.Slug, model.ID))
	}
	return ids, nil
}

// Pass runs one refresh pass over fetchers and stores what it finds. A provider
// that is signed out is skipped, a failed or empty fetch is recorded on the
// result, and a good fetch lands in the live store. The whole pass is bounded by
// ctx.
func Pass(ctx context.Context, fetchers []Fetcher, client *http.Client) []Result {
	results := make([]Result, 0, len(fetchers))
	for _, fetcher := range fetchers {
		result := Result{Subscription: fetcher.Subscription, Label: fetcher.Label}
		if fetcher.SignedIn != nil && !fetcher.SignedIn() {
			result.Skipped = true
			results = append(results, result)
			continue
		}
		models, err := fetcher.Fetch(ctx)
		switch {
		case err != nil:
			result.Err = err
		case len(models) == 0:
			result.Err = errors.New("empty model list")
		default:
			// Count is what the store kept, not what arrived: cleaning can
			// drop duplicates and blanks, and a list that cleans to nothing
			// is a failed read, not a quiet no-op.
			if result.Count = llm.SetRefreshedModels(fetcher.Subscription, models, time.Now()); result.Count == 0 {
				result.Err = errors.New("empty model list")
			}
		}
		results = append(results, result)
	}
	return results
}

// Start runs the refresh loop until ctx is done. The first pass waits seconds
// after boot so process startup is never delayed by a network read, then the
// loop ticks every CERAA_MODEL_REFRESH_HOURS hours (default 6, minimum 1).
func Start(ctx context.Context) {
	interval := 6 * time.Hour
	if raw := strings.TrimSpace(os.Getenv("CERAA_MODEL_REFRESH_HOURS")); raw != "" {
		if hours, err := strconv.ParseFloat(raw, 64); err == nil && hours > 0 {
			interval = time.Duration(hours * float64(time.Hour))
		}
	}
	if interval < time.Hour {
		interval = time.Hour
	}
	go loop(ctx, interval)
}

func loop(ctx context.Context, interval time.Duration) {
	client := httppool.With(15 * time.Second)
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Second):
	}
	logPass(ctx, client)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			logPass(ctx, client)
		}
	}
}

func logPass(ctx context.Context, client *http.Client) {
	for _, result := range Pass(ctx, DefaultFetchers(client), client) {
		switch {
		case result.Skipped:
			fmt.Printf("modelrefresh %s: not signed in, live list kept\n", result.Label)
		case result.Err != nil:
			fmt.Printf("modelrefresh %s: kept live list: %v\n", result.Label, result.Err)
		default:
			fmt.Printf("modelrefresh %s: %d live models\n", result.Label, result.Count)
		}
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// CacheTTL bounds how old a live list may be before a picker-open fetch.
const CacheTTL = 15 * time.Minute

// RefreshOne fetches one subscription now when its cached list is stale.
// Returns models, source ("live", "cache", or "none"), and fetch error.
func RefreshOne(ctx context.Context, subscription string) ([]string, string, error) {
	if models, at, ok := llm.RefreshedModels(subscription); ok && time.Since(at) < CacheTTL {
		return models, "cache", nil
	}
	client := httppool.With(15 * time.Second)
	for _, fetcher := range DefaultFetchers(client) {
		if fetcher.Subscription != subscription {
			continue
		}
		if fetcher.SignedIn != nil && !fetcher.SignedIn() {
			break
		}
		models, err := fetcher.Fetch(ctx)
		if err == nil && len(models) > 0 && llm.SetRefreshedModels(subscription, models, time.Now()) > 0 {
			got, _, _ := llm.RefreshedModels(subscription)
			return got, "live", nil
		}
		if models, _, ok := llm.RefreshedModels(subscription); ok {
			return models, "cache", err
		}
		return nil, "none", err
	}
	if models, _, ok := llm.RefreshedModels(subscription); ok {
		return models, "cache", nil
	}
	return nil, "none", nil
}

// ModelsURL derives the models endpoint from a configured base or chat URL.
func ModelsURL(endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	for _, suffix := range []string{"/chat/completions", "/responses", "/messages"} {
		base = strings.TrimSuffix(base, suffix)
	}
	if strings.HasSuffix(base, "/models") {
		return base
	}
	return base + "/models"
}

// FetchEndpointModels reads a custom endpoint's own model list server-side,
// so the stored key never reaches the page.
func FetchEndpointModels(ctx context.Context, endpoint, key string) ([]string, error) {
	headers := map[string]string{"User-Agent": "ceraa/" + build.Version}
	if strings.TrimSpace(key) != "" {
		headers["Authorization"] = "Bearer " + key
	}
	return openAIModelIDs(ctx, httppool.With(15*time.Second), ModelsURL(endpoint), headers)
}

// providerErrorDetail extracts a short provider reason, never credentials.
func providerErrorDetail(body []byte) string {
	var payload struct {
		Detail string `json:"detail"`
		Error  struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
		Message string `json:"message"`
	}
	detail := ""
	if json.Unmarshal(body, &payload) == nil {
		detail = firstNonEmpty(payload.Detail, payload.Error.Message, payload.Message)
		if payload.Error.Code != "" && detail != "" {
			detail += " (" + payload.Error.Code + ")"
		}
	}
	detail = strings.TrimSpace(detail)
	if len(detail) > 240 {
		detail = detail[:240] + "..."
	}
	return detail
}
