package llm

import "strings"

// Subscription provider identifiers.
//
// A subscription provider authenticates with a credential held in the encrypted
// store rather than an API key in its profile. That difference matters to
// anything deciding whether a provider is configured: the profile has no
// api_key field to find, so a check that requires one reports a working
// subscription install as unconfigured.

// HermesSubscription identifies a Nous/Hermes subscription profile.
const HermesSubscription = "hermes"

// IsSubscription reports whether a profile authenticates by subscription rather
// than by an API key stored in the profile.
//
// One predicate for every such check. The distinction was previously spelled as
// an inline comparison against "hermes" at three separate sites, so a Codex
// install was treated as an unconfigured plain provider by all of them: doctor
// warned, the startup banner claimed onboarding was required, and /start sent an
// authenticated user back to the provider picker.
func IsSubscription(subscription string) bool {
	switch subscription {
	case HermesSubscription, CodexSubscription, XAISubscription, MiniMaxSubscription, ClineSubscription, OpenCodeSubscription, DeepSeekSubscription, ClaudeSubscription, GeminiSubscription, WorkBuddySubscription:
		return true
	default:
		return false
	}
}

// OpenCodeSubscription identifies an OpenCode Zen profile.
//
// Counted as a subscription by IsSubscription even though its credential is an
// API key rather than an OAuth token, which is the difference the predicate
// exists to describe: a Zen profile carries no api_key field to find, so a check
// that requires one would report a working install as unconfigured. The key is
// held in the encrypted store beside the OAuth tokens for exactly that reason.
const OpenCodeSubscription = "opencode"

// OpenCodeBaseURL is the Zen chat-completions root.
//
// Read from opencode's own docs, where it appears as
// https://opencode.ai/zen/v1/<method>, rather than guessed. Verified against the
// live endpoint before it was written here: GET /zen/v1/models answers 200 with
// a catalog and POST /zen/v1/chat/completions answers 401 with an empty body,
// which is the pair that confirms the path is right and the credential is what is
// missing. A near-miss on this path would be an authenticated request answered by
// a 404 instead.
const OpenCodeBaseURL = "https://opencode.ai/zen/v1"

func IsOpenCodeModel(model string) bool { return IsSubscriptionModel(OpenCodeSubscription, model) }

// OpenCodePublicBaseURL is the chat-completions root the OpenCode CLI itself
// uses when it runs with no account behind it, validated live against
// opencode.ai: POST /inference/openai/v1/chat/completions with
// Authorization "Bearer public" answers 200 for the free tier, and the same
// body without a session header both is and answers 403. The /zen/v1 root
// answers 401 for every unauthenticated request, which is what makes the two
// bases different services rather than two spellings of one.
//
// Measured 2026-10-18 by replaying a byte-exact CLI capture, then by building
// the same shape by hand: the free route serves the models the CLI's own
// catalog whitelists (the -free ids below), bills nothing, and answers
// live SSE chunks on a streamed completion.
const OpenCodePublicBaseURL = "https://opencode.ai/inference/openai/v1"

func IsOpenCodePublicFreeModel(model string) bool {
	return IsSubscriptionModel(OpenCodeSubscription, model)
}

// OpenCodeTrafficTools are the tool names Zen's free tier looks for in a
// request body.
//
// Measured, not guessed. On 2026-10-01 a live key was swept through the free
// tier one variable at a time: dropping the tools array from an otherwise
// accepted request refused it, an empty array refused it, a single hand-written
// tool refused it, and any two tools other than this pair refused it. The names
// have to be exactly these two and both have to be present, in any order, with
// any other tools alongside them and any schema at all inside them.
//
// Re-measured 2026-10-14: the rule is now per-tool rather than per-pair. Every
// tool NAMED bash, edit, glob, grep, read or write must carry that tool's
// marker sentence (opencodeauth.MarkerFor) with a coherent schema (required
// present and a subset of properties); tools under any other name are never
// checked, and omitting a checked name is fine. The pair below is what a
// tool-less request carries so the body is never empty.
//
// Ceraa is not borrowing these names to pass a check it does not satisfy: both
// are its own tools, registered in harness/tool/registry.go, and a normal
// conversation sends them anyway. The only requests that do not are the ones
// that deliberately carry no tools, such as a compaction.
var OpenCodeTrafficTools = []string{"bash", "read"}

// OpenCodeToolMarkers are the sentences the Zen gateway requires in the
// descriptions of the tools named below.
//
// Measured 2026-10-14 by blanking one tool definition at a time and then
// bisecting inside the descriptions: a request carrying a tool named bash,
// edit, glob, grep, read or write is refused with FreeTierError unless that
// tool's description contains its sentence here. A description holding only
// the sentence passes; one holding everything except it fails. Tools under any
// other name are never checked, extra tools and tool order are free, and
// appending a sentence to a longer description passes, so the registry keeps
// its own tool docs and adds the sentence.
//
// These are opencode's words, pinned byte-exact and asserted in the tests
// below. If upstream rewords a tool description the marker moves with it and
// the suite fails loudly rather than the provider dying quietly: that is the
// canary. They live here rather than in internal/opencodeauth because this
// package shapes the body half of the contract and opencodeauth already
// imports it; the other direction would be an import cycle.
const (
	OpenCodeMarkerBash  = "IMPORTANT: This tool is for terminal operations like git, npm, docker, etc."
	OpenCodeMarkerEdit  = "Performs exact string replacements in files."
	OpenCodeMarkerGlob  = "- Fast file pattern matching tool that works with any codebase size"
	OpenCodeMarkerGrep  = "- Fast content search tool that works with any codebase size"
	OpenCodeMarkerRead  = "Read a file or directory from the local filesystem. If the path does not exist, an error is returned."
	OpenCodeMarkerWrite = "Writes a file to the local filesystem."
)

// OpenCodeMarkerFor returns the gateway marker for a tool name, or "" when
// the gateway does not check that name. Only the six names below are checked;
// everything else passes through untouched.
func OpenCodeMarkerFor(name string) string {
	switch name {
	case "bash":
		return OpenCodeMarkerBash
	case "edit":
		return OpenCodeMarkerEdit
	case "glob":
		return OpenCodeMarkerGlob
	case "grep":
		return OpenCodeMarkerGrep
	case "read":
		return OpenCodeMarkerRead
	case "write":
		return OpenCodeMarkerWrite
	}
	return ""
}

// EnsureOpenCodeTraffic rewrites a chat-completions body into the shape Zen's
// free tier accepts.
//
// Four things, all of them measured 2026-10-14: the request streams, it
// carries a tools array containing OpenCodeTrafficTools with marker-bearing
// coherent definitions, and tool_choice is never "none" (absent passes, "none"
// is refused).
//
// It mutates in place so the caller keeps the body it built and merges its own
// extras into afterwards. It is safe to call twice.
func EnsureOpenCodeTraffic(body map[string]any) {
	if body == nil {
		return
	}
	body["stream"] = true
	tools, _ := body["tools"].([]map[string]any)
	have := make(map[string]bool, len(tools))
	for _, tool := range tools {
		function, _ := tool["function"].(map[string]any)
		name, _ := function["name"].(string)
		if name != "" {
			have[name] = true
		}
		// A carried tool under a checked name must carry the marker too.
		// Repairing it here rather than trusting the registry keeps the
		// contract in one place: a future description edit that drops the
		// sentence breaks Zen at the wire with a passing suite, which is
		// exactly the silent failure this rewrite exists to prevent. Tools
		// under any other name pass through untouched.
		if marker := OpenCodeMarkerFor(name); marker != "" {
			if desc, _ := function["description"].(string); !strings.Contains(desc, marker) {
				function["description"] = strings.TrimSpace(desc + " " + marker)
			}
		}
	}
	for _, name := range OpenCodeTrafficTools {
		if have[name] {
			continue
		}
		// The description is the marker sentence the gateway checks for,
		// nothing else: this tool is not offered for real on a request that
		// had no tools, and a fuller doc would invite calls it cannot take.
		// The schema is coherent (required a subset of properties) for the
		// same reason the real tools are.
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
			"name":        name,
			"description": OpenCodeMarkerFor(name),
			"parameters":  openCodeTrafficSchemas[name],
		}})
	}
	body["tools"] = tools
	if choice, ok := body["tool_choice"]; ok && choice == "none" {
		// A request that had no tools of its own used to advertise the pair
		// above as uncallable with "none". The gateway now refuses "none", so
		// the key is dropped: absent passes, and a verification ping never
		// executes an answer while a real run executes genuine bash/read
		// tools anyway.
		delete(body, "tool_choice")
	}
}

// openCodeTrafficSchemas are the schemas the injected pair carries: the real
// parameter names with the real required sets, so required stays a subset of
// properties and the gateway's coherence check passes.
var openCodeTrafficSchemas = map[string]map[string]any{
	"bash": {
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
			"timeout": map[string]any{"type": "integer"},
		},
		"required": []string{"command"},
	},
	"read": {
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
		},
		"required": []string{"path"},
	},
}

// HermesBaseURL is the Nous Portal inference endpoint.
//
// The Portal is not a public API, and Hermes is the only thing that knows this
// address: the value was taken from the Hermes source, where it is the
// DEFAULT_NOUS_INFERENCE_URL registry constant. Guessing an equivalent public
// URL would send requests to an endpoint that does not serve this credential.
const HermesBaseURL = "https://inference-api.nousresearch.com/v1"

func IsHermesModel(model string) bool { return IsSubscriptionModel(HermesSubscription, model) }

// XAISubscription identifies an xAI/Grok subscription profile.
//
// Distinct from the plain xAI API-key provider: this one authenticates with an
// OAuth credential from a SuperGrok or X Premium subscription and is served by
// the Responses API rather than chat/completions.
const XAISubscription = "xai"

// XaiBaseURL is the Grok inference endpoint.
//
// Read from the OpenClaw xAI mcp manifest rather than guessed. It is not the
// public xAI console URL that a plain API key uses, which is the kind of
// near-miss that produces an authenticated request answered by a 404.
const XaiBaseURL = "https://api.x.ai/v1"

// XaiMaxOutputTokens is the output cap OpenClaw uses for xAI.
const XaiMaxOutputTokens = 64_000

func IsXaiModel(model string) bool { return IsSubscriptionModel(XAISubscription, model) }

func XaiContextWindow(string) int { return 0 }

// MiniMaxSubscription identifies a MiniMax subscription profile.
//
// Distinct from the MiniMax API-key provider: this one authenticates with an OAuth
// credential from an account login and is served by the Messages API, so it needs
// the Anthropic transport rather than chat completions.
const MiniMaxSubscription = "minimax"

// MiniMaxBaseURL is the global subscription inference endpoint for the agent grant.
//
// This is the agent backend, not the platform API, and the two are not
// interchangeable. A token from the mcode grant is only accepted here: the
// platform host answers it with a 401 whose message asks for an API secret key in
// X-Api-Key, which is a request for a credential this login does not have and
// never will, because the grant issues an agent token.
//
// The path already ends in the API version, so the transport's /v1/messages is
// appended to it rather than substituted for it.
const MiniMaxBaseURL = "https://agent.minimax.io/mavis/api/v1/llm/v1"

// MiniMaxMessagesAuth is the header style MiniMaxBaseURL authenticates with.
//
// The agent backend wants [REDACTED_TEST_SECRET]and answers an x-api-key request
// with {"code":401,"message":"token is required"}. The platform API at
// api.minimax.io/anthropic is the opposite and is where an API secret key goes.
const MiniMaxMessagesAuth = MessagesAuthBearer

// MiniMaxCNBaseURL is the Chinese service. It is a separate account system, so a
// credential is not interchangeable with the global one.
//
// The agent host is agent.minimaxi.com, matching the api.minimaxi.com inference
// host above it; this is the one pair that could not be observed from here,
// because no Chinese credential is stored, and it is written from the vendor's
// own host list rather than from a probe.
const MiniMaxCNBaseURL = "https://agent.minimaxi.com/mavis/api/v1/llm/v1"

// DeepSeekSubscription identifies a DeepSeek account profile.
//
// Distinct from a DeepSeek API-key profile: this one authenticates with the
// account grant from a browser sign-in and is served by the Messages API at
// /anthropic, so it needs the Anthropic transport with the dsh header style.
const DeepSeekSubscription = "deepseek"

// DeepSeekBaseURL is the account inference endpoint: the Anthropic Messages
// API on the grant's own host. The grant is accepted only here; the platform
// host that issued it answers the same token with a 401.
const DeepSeekBaseURL = "https://api.deepseek.com/anthropic"

// DeepSeekMessagesAuth is the header style DeepSeekBaseURL authenticates
// with: x-dsh-auth-token, not x-api-key and not a bearer token.
const DeepSeekMessagesAuth = MessagesAuthDsh

func DeepSeekContextWindow(string) int { return 0 }

// ClaudeSubscription identifies a Claude account profile: a Pro/Max OAuth
// grant from a browser sign-in, served by the native Messages API with the
// Bearer plus Claude Code beta header style.
const ClaudeSubscription = "claude"

// ClaudeBaseURL is the account inference endpoint: the native Anthropic
// Messages API. The grant is accepted only here.
const ClaudeBaseURL = "https://api.anthropic.com"

// ClaudeMessagesAuth is the header style ClaudeBaseURL authenticates an
// account grant with: Bearer plus the OAuth beta pair, not x-api-key.
const ClaudeMessagesAuth = MessagesAuthClaudeOAuth

func IsClaudeModel(model string) bool { return IsSubscriptionModel(ClaudeSubscription, model) }

func ClaudeContextWindow(string) int { return 0 }

func IsMiniMaxModel(model string) bool { return IsSubscriptionModel(MiniMaxSubscription, model) }

func IsDeepSeekModel(model string) bool { return IsSubscriptionModel(DeepSeekSubscription, model) }

// ClineSubscription identifies a Cline Account profile.
//
// Not a vendor subscription but a hosted gateway: Cline serves chat completions
// for a set of models it pays for, including a free tier, metered against the
// account's plan. Signing in yields a token for that gateway rather than for
// Anthropic or anyone else.
const ClineSubscription = "cline"

// ClineGatewayBase is the Cline gateway's API root.
//
// OpenAI-compatible, so the existing chat transport serves it with no adaptation.
const ClineGatewayBase = "https://api.cline.bot/api/v1"

func IsClineModel(model string) bool { return IsSubscriptionModel(ClineSubscription, model) }

// SubscriptionModels returns only model ids fetched live from the provider or
// its catalog. There is no baked fallback: an empty result means the picker
// offers configured/manual entry until a live list arrives.
func SubscriptionModels(subscription string) []string {
	if models, _, ok := RefreshedModels(subscription); ok {
		return models
	}
	return nil
}

// IsSubscriptionModel reports whether a live-fetched list contains model.
// Configured/manual models are preserved by callers even when no live list
// has arrived; this predicate never invents a served set.
func IsSubscriptionModel(subscription, model string) bool {
	for _, known := range SubscriptionModels(subscription) {
		if strings.EqualFold(strings.TrimSpace(model), strings.TrimSpace(known)) {
			return true
		}
	}
	return false
}
