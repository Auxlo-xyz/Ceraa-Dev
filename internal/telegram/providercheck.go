package telegram

import (
	"bytes"
	"ceraa/harness/llm"
	"ceraa/internal/httppool"
	"ceraa/internal/opencodeauth"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// verifyProvider issues one minimal, non-streaming chat completion so a
// provider profile is only saved after the base URL, model, and key have
// actually been shown to work.
//
// Without this, onboarding accepted anything and the first real task was the
// first thing that ever contacted the provider, so a wrong key or a model the
// endpoint does not serve surfaced as a bare HTTP error mid-run with no
// indication of which of the three values was wrong.
func verifyProvider(ctx context.Context, baseURL, apiKey, model string) error {
	return verifyProviderWithHeaders(ctx, baseURL, apiKey, model, nil)
}

// verifyProviderWithHeaders is verifyProvider for a gateway that expects a
// header contract on every request.
//
// The check has to send what real traffic will send. Verifying Zen with a bare
// Authorization header would be a different request from the one the transport
// makes, so the check could pass or fail for reasons that have nothing to do with
// whether the provider works once configured.
//
// Headers are applied before Content-Type and Authorization, so neither of the
// ones the check owns can be replaced by a header the caller passed.
func verifyProviderWithHeaders(ctx context.Context, baseURL, apiKey, model string, headers map[string]string) error {
	endpoint, err := providerCompletionsURL(baseURL)
	if err != nil {
		return err
	}
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("no model id given")
	}
	payload := map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "ping"}},
		"max_tokens": 8,
		"stream":     false,
	}
	// The check has to send what real traffic will send. Zen's gateway reads the
	// header contract and the body shape as one thing, so a bare non-streaming
	// ping under the right headers is refused exactly as the real request would
	// be - and would then be reported as a bad key.
	if _, openCodeContract := headers[opencodeauth.HeaderSession]; openCodeContract {
		llm.EnsureOpenCodeTraffic(payload)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if err := llm.ScrubProviderRequest(req); err != nil {
		return err
	}
	resp, err := llm.GuardedProviderClient(httppool.With(20 * time.Second)).Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	message := providerErrorText(body)
	// The status and the server's words are not an instruction. Zen refuses
	// three different ways and each has its own fix, none of which is the key
	// that was just typed, so the caller is told what to do rather than what
	// came back.
	if hint := providerFailureHint(body); hint != "" {
		message += "\n\n" + hint
	}
	return fmt.Errorf("provider returned HTTP %d: %s", resp.StatusCode, message)
}

// verifyOpenCodeKey proves an OpenCode Zen key against the gateway's own
// credential route instead of a chat completion. Measured live 2026-11-16:
// GET /zen/v1/models answers 200 with the catalog for a working key, and 401
// {"error":{"type":"authentication_error","message":"Invalid credential"}}
// for a bad one, with or without the session headers - auth is the only gate
// on that route. It also answers 200 with no Authorization at all, so the 200
// means something only when the key is actually sent.
//
// The chat-completion probe the other providers get would tie the verdict to
// one model id, and the gateway refuses per model rather than per client: a
// perfectly good key could fail onboarding because the probe model was gated
// or retired. The key check checks the key; the model still has to prove
// itself on the first real task, where the failure hint can name it.
func verifyOpenCodeKey(ctx context.Context, baseURL, apiKey string, headers map[string]string) error {
	if strings.TrimSpace(apiKey) == "" {
		return fmt.Errorf("no key given")
	}
	endpoint, err := providerModelsURL(baseURL)
	if err != nil {
		return err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if err := llm.ScrubProviderRequest(req); err != nil {
		return err
	}
	resp, err := llm.GuardedProviderClient(httppool.With(20 * time.Second)).Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	message := providerErrorText(body)
	if hint := providerFailureHint(body); hint != "" {
		message += "\n\n" + hint
	}
	return fmt.Errorf("provider returned HTTP %d: %s", resp.StatusCode, message)
}

// providerModelsURL normalizes a configured base URL into the /models
// endpoint, tolerating a trailing slash or a base that names the completions
// path instead.
func providerModelsURL(baseURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch {
	case trimmed == "":
		return "", fmt.Errorf("provider URL is empty")
	case llm.ValidateProviderURL(trimmed) != nil:
		return "", llm.ValidateProviderURL(trimmed)
	case strings.HasSuffix(trimmed, "/chat/completions"):
		trimmed = strings.TrimSuffix(trimmed, "/chat/completions")
	}
	if !strings.HasSuffix(trimmed, "/models") {
		trimmed += "/models"
	}
	return trimmed, nil
}

// providerCompletionsURL normalizes a configured base URL into a completions
// endpoint, tolerating a trailing slash or a base that already names the path.
func providerCompletionsURL(baseURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch {
	case trimmed == "":
		return "", fmt.Errorf("provider URL is empty")
	case llm.ValidateProviderURL(trimmed) != nil:
		return "", llm.ValidateProviderURL(trimmed)
	case strings.HasSuffix(trimmed, "/chat/completions"):
		return trimmed, nil
	}
	return trimmed + "/chat/completions", nil
}

// providerErrorText pulls a human-readable message out of an error body.
// Providers disagree on shape: OpenAI-style uses a string, Gemini returns a
// single-element array of objects, and some gateways return plain text.
func providerErrorText(body []byte) string {
	var single struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &single) == nil {
		if single.Message != "" {
			return single.Message
		}
		if single.Detail != "" {
			return single.Detail
		}
		switch typed := single.Error.(type) {
		case string:
			if typed != "" {
				return typed
			}
		case map[string]any:
			if message, ok := typed["message"].(string); ok && message != "" {
				return message
			}
		}
	}
	// Gemini-style: a single-element array of {error:{message}}.
	var many []map[string]any
	if json.Unmarshal(body, &many) == nil {
		for _, entry := range many {
			if inner, ok := entry["error"].(map[string]any); ok {
				if message, ok := inner["message"].(string); ok && message != "" {
					return message
				}
			}
			if message, ok := entry["message"].(string); ok && message != "" {
				return message
			}
		}
	}
	text := strings.TrimSpace(string(body))
	if len(text) > 200 {
		text = text[:200]
	}
	if text == "" {
		return "(empty response body)"
	}
	return text
}

// providerFailureHint says what to do about a refusal, or returns "" when the
// error is not one this code recognises.
//
// Sweeping Zen's catalog with a live key on 2026-10-01 found exactly three ways
// it says no, and the default model was on the wrong side of one of them: the
// free tier is refused per model rather than per client, so a request that is
// accepted for one free id is refused for the next, and neither the id nor the
// refusal says so.
//
// Re-measured 2026-10-14 against the 1.19.0 client: the refusal also fires
// when the request misses the gateway contract (a bare User-Agent with no
// suffix, a session id with a random sequence counter, tool definitions
// without the marker sentences), and it reads exactly like a gated model.
// Ceraa sends the full contract, so a refusal past this point names the model,
// not the key and not the shape.
func providerFailureHint(body []byte) string {
	text := string(body)
	switch {
	case strings.Contains(text, "FreeTierError"), strings.Contains(text, "free tier can only be used"):
		return "That model is only served from inside the OpenCode app, so no key works for it from here. " +
			"Pick another model under Model, or type one in the Mini App."
	case strings.Contains(text, "Insufficient account funds"):
		return "The key is good, the model is good, and the account has no balance. " +
			"Add funds at opencode.ai, or pick a free model under Model."
	case strings.Contains(text, "OpenCode Go subscription"):
		return "That model belongs to OpenCode Go, which needs a $10/month subscription. " +
			"Zen models under Model do not."
	case strings.Contains(text, "ModelProtocolUnsupported"), strings.Contains(text, "does not support this protocol"):
		return "That model does not work the way Ceraa talks to providers, so no key works for it from here. " +
			"Pick another model under Model, or type one in the Mini App."
	case strings.Contains(text, "Cannot find any route") && strings.Contains(text, "chat/completions"):
		return "Zen cannot serve that model this way. " +
			"Pick another model under Model, or type one in the Mini App."
	case strings.Contains(text, "Model is unavailable"):
		return "Zen does not serve that model. Pick one under Model rather than typing one."
	case strings.Contains(text, "ModelDeprecated"), strings.Contains(text, "has been deprecated"):
		return "That model has been retired. Pick one under Model rather than typing one."
	case strings.Contains(text, "Invalid API key"), strings.Contains(text, "Invalid credential"):
		return "Zen did not accept that key. Copy it again from opencode.ai."
	}
	return ""
}

// providerCheckFailureText turns a failed provider check into the one
// plain line the chat sees. A recognised hint (the key is good, the
// account has no balance) is kept as it is; the raw status and body
// stay in the log.
func providerCheckFailureText(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, "\n\n"); i >= 0 {
		return "❌ " + strings.TrimSpace(msg[i+2:]) + "\n\nNothing was saved. Check the details and try again."
	}
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "401"), strings.Contains(lower, "403"),
		strings.Contains(lower, "invalid"), strings.Contains(lower, "unauthorized"):
		return "❌ That provider did not accept the key. Nothing was saved. Copy the key again and try once more."
	case strings.Contains(lower, "cannot reach"), strings.Contains(lower, "no such host"),
		strings.Contains(lower, "connection"):
		return "❌ I could not reach that provider address. Nothing was saved. Check the address and try again."
	case strings.Contains(lower, "404"), strings.Contains(lower, "not found"):
		return "❌ That provider answered, but not at that address or for that model. Nothing was saved. Check both and try again."
	}
	return "❌ That provider did not answer as expected. Nothing was saved. Check the details and try again."
}
