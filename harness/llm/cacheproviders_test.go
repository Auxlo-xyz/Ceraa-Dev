package llm

import "testing"

// The OpenAI-family cache controls follow the configured TTL onto the request
// body, and nothing is written when nothing was asked for.
func TestOpenAICacheFieldsFollowTheConfiguredTTL(t *testing.T) {
	for _, ttl := range []string{"30m", "12h"} {
		body := map[string]any{}
		openAICacheFields(body, ProviderConfig{PromptCacheTTL: ttl})
		options, ok := body["prompt_cache_options"].(map[string]any)
		if !ok || options["ttl"] != ttl {
			t.Fatalf("ttl %s wrote %v, want prompt_cache_options.ttl=%s", ttl, body, ttl)
		}
		if _, sent := body["prompt_cache_retention"]; sent {
			t.Fatalf("ttl %s also wrote a retention field: %v", ttl, body)
		}
	}
	body := map[string]any{}
	openAICacheFields(body, ProviderConfig{PromptCacheTTL: "24h"})
	if body["prompt_cache_retention"] != "24h" {
		t.Fatalf("24h wrote %v, want prompt_cache_retention=24h", body)
	}
	for _, ttl := range []string{"", "2h", "1h"} {
		body := map[string]any{}
		openAICacheFields(body, ProviderConfig{PromptCacheTTL: ttl})
		if len(body) != 0 {
			t.Fatalf("ttl %q wrote %v, want nothing", ttl, body)
		}
	}
}

// The service tier reaches OpenAI's body and no one else's: Anthropic's
// service_tier takes a different vocabulary, and a value outside it is not
// forwarded at all.
func TestServiceTierIsSentOnlyWhereItIsUnderstood(t *testing.T) {
	body := map[string]any{}
	addServiceTierField(body, ProviderConfig{BaseURL: "https://api.openai.com/v1", ServiceTier: "flex"})
	if body["service_tier"] != "flex" {
		t.Fatalf("openai body = %v, want service_tier=flex", body)
	}
	body = map[string]any{}
	addServiceTierField(body, ProviderConfig{BaseURL: "https://api.anthropic.com", ServiceTier: "flex"})
	if _, sent := body["service_tier"]; sent {
		t.Fatalf("anthropic was sent a service tier: %v", body)
	}
	body = map[string]any{}
	addServiceTierField(body, ProviderConfig{BaseURL: "https://api.openai.com/v1", ServiceTier: "turbo"})
	if _, sent := body["service_tier"]; sent {
		t.Fatalf("an unknown tier was sent: %v", body)
	}
}
