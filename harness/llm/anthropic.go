package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The Anthropic Messages transport.
//
// Written for two consumers: Anthropic proper, and any provider that speaks the
// Messages API rather than OpenAI chat completions. MiniMax is the second, at
// https://api.minimax.io/anthropic, which is why this is not an "anthropic.go"
// with an Anthropic URL baked in.
//
// The shape was taken from the Hermes agent's anthropic_adapter.py, which is a
// working implementation of the same API rather than a description of it, so the
// field names here are the ones that are known to work against MiniMax too.

// anthropicMessagesURL resolves the messages path against a configured base.
//
// A base ending in /anthropic or /v1 is already the prefix, so nothing is
// appended twice. Anything else gets /v1/messages, which is the documented path.
// anthropicImageBlocks turns image paths into Messages image blocks.
//
// The file is loaded, resized and re-encoded here rather than earlier, so the
// session stores a path and never a copy of the picture. The resize is
// deterministic, so the same image produces the same bytes on a later request
// and still matches the cached prefix.
//
// A missing marker renders as a text note: the runner recorded that the image
// was once carried but can no longer be served, and the note stays in every
// later request instead of the block silently appearing and disappearing. Any
// other unreadable path yields no block: the result text already says what
// was attached, so the turn degrades to a description rather than failing.
func anthropicImageBlocks(plan MediaPlan, paths []string) []map[string]any {
	blocks := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		if IsMissingImage(path) {
			blocks = append(blocks, map[string]any{"type": "text", "text": MissingImageNote(path)})
			continue
		}
		if stub := plan.StubFor(path); stub != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": stub})
			continue
		}
		attachment, ok := plan.AttachmentFor(path)
		if !ok {
			continue
		}
		blocks = append(blocks, map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": attachment.MimeType,
				"data":       attachment.Base64Data(),
			},
		})
	}
	return blocks
}

// MessagesAuthBearer is the MessagesAuthStyle for a host that authenticates with
// [REDACTED_TEST_SECRET]rather than x-api-key.
const MessagesAuthBearer = "bearer"

// MessagesAuthDsh is the MessagesAuthStyle for a host that authenticates with
// x-dsh-auth-token: the DeepSeek account grant. Declared here rather than in
// the auth package so the transport owns every header it can send; the token
// itself still comes from the auth package, never from this file.
const MessagesAuthDsh = "dsh"

// MessagesAuthClaudeOAuth is the MessagesAuthStyle for a Claude account
// grant: [REDACTED_TEST_SECRET]plus the Claude Code beta headers, on the
// native endpoint. Same ownership rule as MessagesAuthDsh. The beta pair is
// what marks the token as an OAuth identity rather than a console key.
const MessagesAuthClaudeOAuth = "claude-oauth"

// ClaudeOAuthBetaHeaders is the anthropic-beta value for an OAuth identity.
// Mirrors claudeauth.OAuthBetaHeaders so a reader finds the wire shape from
// either side; the transport is the side that sends it.
const ClaudeOAuthBetaHeaders = "claude-code-20250219, oauth-2025-04-20"

func anthropicMessagesURL(base string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(trimmed, "/messages") {
		return trimmed
	}
	// A base that already names the API version gets /messages appended, not
	// /v1/messages. MiniMax's agent backend is served from a base ending in /v1,
	// and appending unconditionally produced .../llm/v1/v1/messages, which is a
	// 404 that reads like a bad path rather than a doubled version.
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed + "/messages"
	}
	return trimmed + "/v1/messages"
}

// anthropicMessage is one turn in the conversation.
//
// The system prompt is not one of these: the Messages API takes it as a separate
// top-level argument, which is also where the cache breakpoints belong, so
// folding it into the first user turn would lose both.
type anthropicMessage struct {
	Role    string           `json:"role"`
	Content []map[string]any `json:"content"`
}

// toolInputBuilder accumulates one tool_use block's input.
//
// A streamed block arrives as an empty object on content_block_start followed by
// input_json_delta fragments that together form the whole object, so the two are
// alternatives rather than halves of one value. Concatenating them produced
// {}{"command":"ls"} and the request then failed to encode.
type toolInputBuilder struct {
	// seed is whatever content_block_start carried.
	seed strings.Builder
	// streamed is the concatenation of the input_json_delta fragments.
	streamed strings.Builder
	// sawStreamed records that at least one fragment arrived, which is what
	// makes the fragments authoritative over the seed.
	sawStreamed bool
}

// thinkingAccumulator rebuilds one thinking block from the stream so it can
// be passed back verbatim. A thinking block carries text plus a signature
// across separate delta events; a redacted block arrives whole in its start
// event and accumulates nothing.
type thinkingAccumulator struct {
	kind      string // "thinking" or "redacted_thinking"
	text      strings.Builder
	signature strings.Builder
	data      string
}

// finalize renders the accumulated block exactly as the API requires it to be
// repeated: type first, then the payload. A thinking block with no signature
// is returned without one rather than refused here; whether the endpoint
// accepts unsigned thinking is its decision, and refusing locally would turn
// a debatable request into a certain failure. Only a block that carried
// nothing at all reports false. A signature-only block still emits, with
// empty thinking text: the endpoint issued that block and expects it back,
// and a trivial step where the model barely deliberates is exactly when the
// text is empty. Dropping it records a thinking-less turn, and every later
// thinking continuation then fails with "thinking must be passed back".
func (a *thinkingAccumulator) finalize() (json.RawMessage, bool) {
	if a.kind == "redacted_thinking" {
		if a.data == "" {
			return nil, false
		}
		encoded, err := json.Marshal(map[string]any{"type": "redacted_thinking", "data": a.data})
		if err != nil {
			return nil, false
		}
		return encoded, true
	}
	if a.text.Len() == 0 && a.signature.Len() == 0 {
		return nil, false
	}
	block := map[string]any{"type": "thinking", "thinking": a.text.String()}
	if a.signature.Len() > 0 {
		block["signature"] = a.signature.String()
	}
	encoded, err := json.Marshal(block)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

// arguments returns the block's input as a single JSON value.
//
// An empty result becomes {} rather than being sent as an absent value, so the
// endpoint is never asked to read a tool call that has no arguments object.
func (b *toolInputBuilder) arguments() string {
	value := ""
	switch {
	case b.sawStreamed:
		value = b.streamed.String()
	case b.seed.Len() > 0:
		value = b.seed.String()
	}
	if strings.TrimSpace(value) == "" {
		return "{}"
	}
	return value
}

// toolInputJSON renders stored tool arguments as one JSON value.
//
// It never fails. This runs on every request, so a refusal here turns one
// malformed entry in history into a session that can never be sent again: the
// same error at step 0 for every later prompt, with no way forward but deleting
// the message that caused it. The fault is already reported where it happened,
// because the executor answers the call with "invalid JSON arguments for
// <tool>", which is what the model sees. What is left here is to keep the
// conversation sendable.
//
// Recovery is FirstMeaningfulJSONValue, shared with the live call path so the
// fused-block shape cannot reach the executor through a different transport.
func toolInputJSON(arguments string) json.RawMessage {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return json.RawMessage("{}")
	}
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	if recovered := FirstMeaningfulJSONValue(trimmed); recovered != "" {
		return json.RawMessage(recovered)
	}
	return json.RawMessage("{}")
}

// encodeAnthropicMessages converts stored items into Anthropic message turns.
//
// The Messages API has no tool role. A tool call becomes an assistant turn holding
// a tool_use block, and the results become a following user turn of tool_result
// blocks. Getting that shape wrong is the single most common reason a Messages
// request is rejected, so the ordering is deliberate: every result is emitted
// after the assistant turn that produced its call.
//
// A result carries the call id, and the name is recovered from the call history
// because the Messages API matches on id and the name is only for readability.
//
// Stored arguments are normalised rather than validated, because an entry that
// will not encode has to be sent anyway: see toolInputJSON.
func encodeAnthropicMessages(items []Item) []anthropicMessage {
	items = normalizeItemsForChat(items)
	plan := PlanRequestMedia(items)
	// One result per call id. History recorded across an interrupted run can hold
	// two, and a duplicate tool_result for the same id is malformed.
	canonical := canonicalToolResults(items)
	emitted := map[string]bool{}

	messages := make([]anthropicMessage, 0, len(items))
	// Results accumulate and are flushed as one user turn, so results for calls
	// made in the same turn stay together and results for different turns do not
	// get spliced into one message.
	var pending []map[string]any
	var pendingOrder []string
	flush := func() {
		if len(pending) == 0 {
			return
		}
		messages = append(messages, anthropicMessage{Role: "user", Content: pending})
		pending = nil
		pendingOrder = nil
	}

	for _, item := range items {
		switch item.Kind {
		case "text":
			if item.Role == RoleSystem {
				// The Messages API takes the system prompt as a top-level argument.
				// Emitting it as a turn as well sends the whole prompt twice: once
				// where it is read and once where it is just more user text.
				continue
			}
			if item.Role == RoleTool {
				// A tool result, which is stored as a text item with the tool role.
				// Duplicates for one call id are collapsed, because a second
				// tool_result for the same id is malformed.
				if chosen, ok := canonical[item.CallID]; ok && (emitted[item.CallID] || item.Output != chosen) {
					continue
				}
				emitted[item.CallID] = true
				content := item.Output
				if strings.TrimSpace(content) == "" {
					content = "No output was produced."
				}
				if !containsString(pendingOrder, item.CallID) {
					pendingOrder = append(pendingOrder, item.CallID)
				}
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": item.CallID,
					"content":     content,
				}
				// An image a read attached travels beside the result text, in the
				// Messages shape. Without this the read returned the file's bytes
				// as text and the model never saw the picture at all.
				if blocks := anthropicImageBlocks(plan, item.Images); len(blocks) > 0 {
					mixed := []any{map[string]any{"type": "text", "text": content}}
					for _, img := range blocks {
						mixed = append(mixed, img)
					}
					block["content"] = mixed
				}
				pending = append(pending, block)
				continue
			}
			// An empty-text assistant turn still carries its thinking when the
			// turn had any: the guard below tests the assembled message, not
			// the text alone, so thinking without prose is emitted rather
			// than dropped.
			content := strings.TrimSpace(item.Text)
			thinking := anthropicThinkingBlocks(item.ReasoningDetails)
			if content == "" && len(thinking) == 0 {
				continue
			}
			flush()
			// Thinking blocks open the message when the turn had them. An
			// assistant turn recorded with thinking but reconstructed without
			// is the request a strict endpoint refuses.
			assembled := make([]map[string]any, 0, len(thinking)+1)
			assembled = append(assembled, thinking...)
			if content != "" {
				assembled = append(assembled, map[string]any{"type": "text", "text": content})
			}
			messages = append(messages, anthropicMessage{
				Role:    normalizeAnthropicRole(item.Role),
				Content: assembled,
			})
		case "tool_call":
			flush()
			input := toolInputJSON(item.Args)
			// Thinking blocks open the message when the turn had them: the
			// call was made under thinking, and the endpoint requires the
			// thinking it already saw to come back with it.
			callContent := append(anthropicThinkingBlocks(item.ReasoningDetails), map[string]any{
				"type":  "tool_use",
				"id":    item.CallID,
				"name":  item.Name,
				"input": input,
			})
			messages = append(messages, anthropicMessage{
				Role:    "assistant",
				Content: callContent,
			})
		case "tool_calls":
			// Parallel calls from one turn arrive as a single item and belong in a
			// single assistant message.
			//
			// This case was missing, so the whole turn was dropped: the switch had
			// no arm for it and fell through, the tool_use blocks never went out,
			// and the tool_results that followed referred to ids the endpoint had
			// never been given. MiniMax's agent backend says so precisely —
			// "invalid params, tool result's tool id … not found (2013)" — and the
			// run fails on the request after the parallel batch. Every other
			// transport handled it, which is why only the Messages API showed it.
			flush()
			blocks := make([]map[string]any, 0, len(item.ToolCalls))
			for _, call := range item.ToolCalls {
				input := toolInputJSON(call.Args)
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    call.ID,
					"name":  call.Name,
					"input": input,
				})
			}
			if len(blocks) == 0 {
				continue
			}
			content := make([]map[string]any, 0, len(blocks)+1)
			// Thinking blocks open the message when the turn had them, for the
			// same reason the single-call case above states: the calls were
			// made under thinking.
			content = append(content, anthropicThinkingBlocks(item.ReasoningDetails)...)
			// Text alongside the calls is part of the same assistant turn, and
			// dropping it loses whatever the model said before calling.
			if text := strings.TrimSpace(item.Text); text != "" {
				content = append(content, map[string]any{"type": "text", "text": text})
			}
			content = append(content, blocks...)
			messages = append(messages, anthropicMessage{Role: "assistant", Content: content})
		}
	}
	flush()
	return messages
}

// anthropicThinkingBlocks returns stored thinking blocks for an assistant
// turn, verbatim and in order. While thinking mode is on, the next request
// must repeat exactly what the model sent: dropping them is a 400 on a strict
// endpoint, and rewording or reordering breaks the signature. Anything that
// is not a thinking-shaped object is ignored, so details recorded by other
// transports pass through untouched rather than being misread as blocks.
func anthropicThinkingBlocks(details json.RawMessage) []map[string]any {
	trimmed := bytes.TrimSpace(details)
	if len(trimmed) == 0 {
		return nil
	}
	var out []map[string]any
	if trimmed[0] == '[' {
		var arr []map[string]any
		if json.Unmarshal(trimmed, &arr) != nil {
			return nil
		}
		for _, block := range arr {
			if block["type"] == "thinking" || block["type"] == "redacted_thinking" {
				out = append(out, block)
			}
		}
		return out
	}
	var single map[string]any
	if json.Unmarshal(trimmed, &single) != nil {
		return nil
	}
	if single["type"] == "thinking" || single["type"] == "redacted_thinking" {
		return []map[string]any{single}
	}
	return nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// joinSystemText collects the system items into the one top-level argument the
// Messages API takes. The system prompt is not a turn there, and leaving it in
// the message list as a user turn would both mislabel it and lose the seam.
func joinSystemText(items []Item) string {
	parts := make([]string, 0, 2)
	for _, item := range items {
		if item.Role == RoleSystem && strings.TrimSpace(item.Text) != "" {
			parts = append(parts, item.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func normalizeAnthropicRole(role Role) string {
	switch role {
	case RoleAssistant:
		return "assistant"
	default:
		// The Messages API accepts only user and assistant, and the system prompt
		// is a separate top-level argument.
		return "user"
	}
}

// anthropicSystemBlocks builds the top-level system argument.
//
// Returned as blocks rather than a string because the cache breakpoints live on
// blocks, and a string cannot carry one. That is the whole reason explicit
// caching needs a real Messages transport: without this the breakpoints written
// earlier have no way to be sent.
func anthropicSystemBlocks(system string, seam int, cfg ProviderConfig) []map[string]any {
	if strings.TrimSpace(system) == "" {
		return nil
	}
	// SystemBlocks already splits at the seam and marks the stable end, which is
	// the whole point of explicit mode: only the stable prefix is cached, and the
	// volatile tail is re-read every turn.
	//
	// The TTL must come from the config, not a constant. It used to be
	// hardcoded CacheTTL5m here while a second, redundant mark on the last block
	// re-applied cacheTTLFor(cfg); removing that redundant mark without also
	// fixing this would have silently downgraded every configured TTL to 5
	// minutes with no error anywhere, which is a billing change made invisibly.
	blocks := SystemBlocks(system, seam, cacheTTLFor(cfg))
	if anthropicCacheMode(cfg) != "explicit" {
		plain := make([]map[string]any, 0, len(blocks))
		for _, block := range blocks {
			text, _ := block["text"].(string)
			if text == "" {
				continue
			}
			plain = append(plain, map[string]any{"type": "text", "text": text})
		}
		return plain
	}
	// Do NOT mark the last block here. SystemBlocks already put cache_control on
	// the STABLE block (blocks[0]); the last block is the VOLATILE tail - the
	// date and live memory. Marking it did the exact opposite of what the seam is
	// for: a date rollover rewrote a cached block and re-billed the entire
	// system prompt after it, while the stable head it should have protected was
	// left unmarked. The Anthropic cache walks forward from a breakpoint, so a
	// breakpoint on volatile text caches volatile text and everything after it.
	//
	// Sole-block guard. SystemBlocks now emits the stable prefix even when it
	// sits under the provider minimum, so a single block reaching here is
	// either a volatile-only prompt (seam 0) or a whole-system prompt under
	// the minimum. Marking the first caches text that changes every turn;
	// marking the second spends a breakpoint the provider discards. The
	// marker goes on only when the sole block is the stable prompt itself
	// (no volatile tail, seam at or past the end) and it clears
	// MinCacheableTokens - a shape SystemBlocks has already marked, which
	// leaves this guard as defence in depth against a future split change.
	if len(blocks) == 1 && seam >= len(system) {
		if _, marked := blocks[0]["cache_control"]; !marked {
			if text, _ := blocks[0]["text"].(string); text != "" && estimateTokens(text) >= MinCacheableTokens {
				blocks[0]["cache_control"] = cacheControl(cacheTTLFor(cfg))
			}
		}
	}
	return blocks
}

// markAnthropicLastStableMessage puts the conversation breakpoint on the last
// message the next request is guaranteed to repeat.
//
// This is the breakpoint that pays. The system prompt is a few thousand tokens;
// a long session carries tens of thousands in the conversation, and that is the
// span worth not paying for twice. A breakpoint caches everything up to and
// including the message it sits on, so the newest usable one covers every
// earlier position and only one slot is spent.
//
// The walk starts below the request's declared ephemeral tail. The compactor
// appends a volatile instruction turn and says so via
// StreamRequest.EphemeralTailCount, so a breakpoint sits on the newest stable
// message instead of on text that changes every turn. It is the same mistake
// the system-blocks seam exists to prevent, made on a larger span of the
// request. A request with no ephemeral tail - the keepalive replay - declares
// zero, and the walk then covers the conversation's final turn.
//
// Walking back rather than skipping by role is deliberate, for the same reason
// markLastStableMessage does it: tool results are most of the input in an agent
// loop, and a rule that skipped them would discard the cacheable span on
// exactly the requests where it is largest.
func markAnthropicLastStableMessage(messages []anthropicMessage, ttl CacheTTL, ephemeralCount int) {
	for i := len(messages) - 1 - ephemeralCount; i >= 0; i-- {
		content := messages[i].Content
		if len(content) == 0 {
			continue
		}
		last := content[len(content)-1]
		if _, marked := last["cache_control"]; marked {
			return
		}
		last["cache_control"] = cacheControl(ttl)
		return
	}
}

// anthropicTools converts tool definitions, adding a cache breakpoint to the last
// one so the tool schemas are cached along with the prompt prefix.
func anthropicTools(tools []ToolDef, cfg ProviderConfig) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	converted := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		converted = append(converted, map[string]any{
			"name":         tool.Name,
			"description":  tool.Description,
			"input_schema": tool.Parameters,
		})
	}
	if anthropicCacheMode(cfg) == "explicit" && len(converted) > 0 {
		// The tool schemas are the largest stable block in the request, so the
		// breakpoint goes on the last one to cache all of them.
		converted[len(converted)-1]["cache_control"] = cacheControl(cacheTTLFor(cfg))
	}
	return converted
}

// anthropicToolChoice maps our tool choice onto the Messages API's vocabulary.
func anthropicToolChoice(choice string) any {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "auto", "":
		return map[string]any{"type": "auto"}
	case "none":
		// The Messages API has no "none", and sending the literal string is a
		// 400. Omitting tool_choice is what the API offers, but with tools in
		// the request it is read as "auto", not as a prohibition: the model may
		// still answer with a tool call. A caller that must not get one has to
		// detect it in the reply, the way the in-band compactor does, because
		// nothing here can forbid it.
		return nil
	case "required", "any":
		return map[string]any{"type": "any"}
	case "tool", "function":
		return map[string]any{"type": "auto"}
	default:
		return map[string]any{"type": "auto"}
	}
}

// cacheTTLFor returns the TTL an Anthropic Messages request caches for.
//
// An unparseable value falls back rather than being sent, because the endpoint
// rejects a TTL it does not recognise and the whole request fails on a field the
// user never sees.
//
// The fallback is one hour rather than the five-minute provider default, and
// that is a deliberate correction rather than a preference. A Messages prompt
// runs to tens of thousands of tokens, a five-minute entry dies in the gap
// between two messages of a Telegram conversation, and every later turn then
// re-bills the whole prompt at write price. The 1-hour write premium, 2x base
// input against 1.25x for 5 minutes, is bought back on the second turn and kept
// on every one after it. cachewarm refreshes the entry at 90% of whichever TTL
// is in force, so a one-hour entry does not need the owner to reply within the
// hour to stay warm - only to reply at all.
//
// An explicit PromptCacheTTL on the profile always wins. This is the default
// for a profile that named none, not an override of one that did. The default
// comes from resolvedCacheTTL, the shared capability table, so the keepalive
// plans against the same number these markers were written with.
func cacheTTLFor(cfg ProviderConfig) CacheTTL {
	return resolvedCacheTTL(cfg)
}

// anthropicCacheMode is promptCacheMode with the Messages default corrected.
//
// An unset mode parses to "auto", and auto on Anthropic is not automatic
// caching: the Messages API caches only what a breakpoint marks, so a profile
// that named no mode sends no cache_control anywhere and silently re-bills the
// entire prompt, tools included, on every single turn. That is the one default
// in this package that is wrong rather than merely conservative, so it is
// corrected here rather than left for every profile to discover.
//
// Profiles written by the builders before that correction carry "auto", so on
// Anthropic proper an explicit "auto" is treated exactly like an unset field
// and promoted the same way; anywhere else the value stands as written.
//
// Only Anthropic proper is corrected. MiniMax's /anthropic endpoint is a
// compatibility layer, and a field it does not understand is a 400 rather than
// a saving, so it keeps whatever the profile said - including nothing, which
// falls back to "auto" below.
func anthropicCacheMode(cfg ProviderConfig) string {
	mode := strings.ToLower(strings.TrimSpace(cfg.PromptCacheMode))
	if mode == "auto" && isAnthropicProper(cfg.BaseURL) {
		mode = ""
	}
	if mode != "" {
		return mode
	}
	if isAnthropicProper(cfg.BaseURL) {
		return "explicit"
	}
	return "auto"
}

// isAnthropicProper reports whether the base URL is Anthropic's own endpoint
// rather than another vendor's Messages-compatible one.
func isAnthropicProper(baseURL string) bool {
	base := strings.ToLower(strings.TrimSpace(baseURL))
	return strings.Contains(base, "anthropic.com")
}

// streamAnthropic runs a Messages API request and reports deltas.
//
// The event names and the usage fields are the API's own, taken from a working
// client rather than from documentation, because MiniMax's compatibility is only
// as good as its fidelity to them.
func (c *StreamingClient) streamAnthropic(ctx context.Context, req StreamRequest, onDelta func(ProviderResponse)) error {
	token, err := c.anthropicToken(ctx)
	if err != nil {
		return err
	}

	// The learned-refusal gate: a model the provider has already refused an
	// image for is not offered one again (see streamOpenAI).
	if ok, _ := ModelSupportsMedia(c.cfg.Model); !ok {
		req.Messages = StripImageItems(req.Messages, ImageOmittedNote(c.cfg.Model))
	}
	messages := encodeAnthropicMessages(req.Messages)
	if len(messages) == 0 {
		return fmt.Errorf("no messages to send to the messages API")
	}
	if anthropicCacheMode(c.cfg) == "explicit" {
		markAnthropicLastStableMessage(messages, cacheTTLFor(c.cfg), req.EphemeralTailCount)
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}
	body := map[string]any{
		"model":      c.cfg.Model,
		"messages":   messages,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if system := anthropicSystemBlocks(joinSystemText(req.Messages), req.SystemCacheSeam, c.cfg); system != nil {
		body["system"] = system
	}
	if tools := anthropicTools(req.Tools, c.cfg); tools != nil {
		body["tools"] = tools
		if choice := anthropicToolChoice(pickToolChoice(req.ToolChoice, c.cfg.ToolChoice)); choice != nil {
			body["tool_choice"] = choice
		}
	}
	if req.Reason != "" {
		// Extended thinking is opt-in and billed differently, so it is only sent when
		// asked for. The shape is the endpoint's own, not ours.
		applyAnthropicThinking(body, req.Reason, maxTokens)
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode messages request: %w", err)
	}
	endpoint := anthropicMessagesURL(c.cfg.BaseURL)

	note := fmt.Sprintf("anthropic model=%s host=%s messages=%d tools=%d\n",
		c.cfg.Model, requestHost(c.cfg.BaseURL), len(messages), len(req.Tools))
	diagNote(note)
	writeDebugNote("anthropic.log", note)

	var lastErr error
	attempts := c.cfg.MaxRetries
	if attempts < 0 {
		attempts = 0
	}
	// A credential rejected before its recorded expiry is recoverable, so one
	// forced exchange is attempted and the request replayed once.
	//
	// The Responses transport has had this since it was written, and MiniMax did
	// not get it with the port: TokenSource.RefreshToken has existed the whole
	// time and nothing on this transport ever called it, because the only caller
	// of the interface lives in streamResponses. A token revoked server-side
	// therefore burned three retries with backoff re-sending the same rejected
	// credential and then failed, on a provider whose access token can renew
	// itself. The accessors also refresh proactively inside a skew, which does
	// not help when the revocation is the reason for the 401.
	refresher := codexRefresher(c.cfg.AnthropicTokens)
	forced := false
	for attempt := 0; attempt <= attempts; attempt++ {
		if c.cfg.OnRetry != nil && attempt > 0 {
			c.cfg.OnRetry(lastErr, attempt, backoff(attempt))
		}
		response, err := c.postAnthropic(ctx, endpoint, token, encoded)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			if attempt < attempts {
				if !sleepContext(ctx, backoff(attempt)) {
					return err
				}
				continue
			}
			return err
		}
		if response.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(io.LimitReader(response.Body, 8192))
			response.Body.Close()
			message := anthropicErrorMessage(raw)
			writeDebugNote("anthropic.log", fmt.Sprintf("anthropic status=%d detail=%s\n", response.StatusCode, message))
			if response.StatusCode == http.StatusUnauthorized && !forced && refresher != nil {
				forced = true
				if refreshed, rerr := refresher.RefreshToken(ctx); rerr == nil && refreshed != "" {
					token = refreshed
					continue
				}
			}
			// 401 is not retryable. It was, until the recovery above existed, which
			// made it the worst case in the set: a credential that cannot be renewed
			// was re-sent three times with 1s/3s/8s of backoff before reporting the
			// same failure. The Responses transport has always excluded it for the
			// same reason.
			perr := &ProviderError{
				Status:    response.StatusCode,
				Body:      message,
				Retryable: response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500,
			}
			lastErr = perr
			if perr.Retryable && attempt < attempts {
				if !sleepContext(ctx, backoff(attempt)) {
					return err
				}
				continue
			}
			return perr
		}
		// This transport has always replayed a stream error, partial output or
		// not, so the caller has to be told to throw away what the failed
		// attempt streamed before the replay lands on top of it.
		emitted := false
		tracked := func(delta ProviderResponse) {
			emitted = true
			if onDelta != nil {
				onDelta(delta)
			}
		}
		streamErr := c.readAnthropicStream(response.Body, tracked)
		response.Body.Close()
		if streamErr != nil {
			lastErr = streamErr
			if ctx.Err() != nil {
				return streamErr
			}
			if attempt < attempts {
				if emitted && c.cfg.OnStreamRestart != nil {
					c.cfg.OnStreamRestart()
				}
				if !sleepContext(ctx, backoff(attempt)) {
					return streamErr
				}
				continue
			}
			return streamErr
		}
		return nil
	}
	return lastErr
}

// anthropicEffort maps our reasoning level onto the Messages API vocabulary.
//
// The effort is not a reasoning parameter: it goes in output_config, and
// reasoning.effort is accepted and ignored, which is a silent way to send a
// setting that appears to work and does nothing. Hermes and the DeepSeek harness
// both name these three fields, so the spelling here is theirs.
// anthropicEffort maps Ceraa's level onto the Messages API's effort vocabulary.
//
// It is one to one, including xhigh and max, which used to collapse into "high"
// and made a model's top tier unreachable. Sending a level the model never
// declared is a 400, so the guarantee comes from Thinking.Resolved rather than
// from here: nothing above high reaches this function unless the catalog said
// the model accepts it, and the reasoning retry catches the case where the
// catalog and the endpoint disagree.
func anthropicEffort(level ReasonLevel) string {
	switch level {
	case ReasonMinimal:
		return "low"
	case ReasonLow:
		return "low"
	case ReasonMedium:
		return "medium"
	case ReasonHigh:
		return "high"
	case ReasonXHigh:
		return "xhigh"
	case ReasonMax:
		return "max"
	default:
		return ""
	}
}

// minimumThinkingBudget is the smallest budget the Messages API accepts.
//
// A budget below the minimum is a hard 400 rather than a clamp, so a request that
// merely asked for thinking would fail outright.
const minimumThinkingBudget = 1024

// applyAnthropicThinking writes the thinking and effort fields.
//
// Adaptive mode is preferred: the endpoint sizes the budget itself, which avoids
// the constraint that budget_tokens must stay below max_tokens. Budget mode is
// kept for a caller that wants to pin it, and the budget is then raised above the
// minimum and held under max_tokens because exceeding max_tokens is a 400 rather
// than a clamp.
func applyAnthropicThinking(body map[string]any, level ReasonLevel, maxTokens int) {
	if level == "" || level == ReasonOff {
		return
	}
	thinking := map[string]any{"type": "adaptive"}
	if effort := anthropicEffort(level); effort != "" {
		// output_config carries the effort. sending reasoning.effort instead is
		// accepted and ignored.
		body["output_config"] = map[string]any{"effort": effort}
	}
	body["thinking"] = thinking
}

// applyAnthropicThinkingBudget pins an explicit budget instead of adaptive mode.
func applyAnthropicThinkingBudget(body map[string]any, budget, maxTokens int) {
	if budget < minimumThinkingBudget {
		budget = minimumThinkingBudget
	}
	// The budget is counted against max_tokens, so a budget at or above it is a
	// 400 rather than a clamp.
	if maxTokens > 0 && budget >= maxTokens {
		budget = maxTokens - 1
		if budget < minimumThinkingBudget {
			return
		}
	}
	body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
}

func pickToolChoice(requested, configured string) string {
	if strings.TrimSpace(requested) != "" {
		return requested
	}
	return configured
}

// anthropicToken resolves the credential for a Messages request.
//
// Two sources, and the order matters. A subscription profile carries a managed
// credential that is refreshed for us; an API-key profile carries the key on the
// profile itself. The managed one wins because it is the one that can renew
// itself, and a profile key is a fallback rather than a peer.
func (c *StreamingClient) anthropicToken(ctx context.Context) (string, error) {
	if c.cfg.AnthropicTokens == nil {
		// No managed credential, so the profile's own key has to serve. Without
		// this the transport refuses outright, which left a plain Anthropic API
		// key unable to use it at all: the Messages transport existed but had no
		// reachable path to a credential.
		if key := strings.TrimSpace(c.cfg.APIKey); key != "" {
			return key, nil
		}
		return "", fmt.Errorf("messages provider selected but no credential is available: sign in or set an API key")
	}
	token, err := c.cfg.AnthropicTokens.AccessToken(ctx)
	if err != nil {
		return "", fmt.Errorf("messages credential unavailable: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("no credential stored for the messages provider")
	}
	return token, nil
}

func (c *StreamingClient) postAnthropic(ctx context.Context, endpoint, token string, encoded []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	// The Messages API on Anthropic, and on MiniMax's platform API, authenticates
	// with x-api-key plus the anthropic-version header, not a bearer token. Sending
	// Authorization instead is a 401 on Anthropic and, on a compatibility host, a
	// differently-shaped error.
	//
	// MiniMax's agent backend is the other way round and says so: it answers an
	// x-api-key request with {"code":401,"message":"token is required"}. So the
	// style is a property of the host, set by the profile, and the token is the
	// same either way. DeepSeek's account endpoint is a third style and says so
	// the same way: an x-api-key or bearer request is not an authorized one.
	switch {
	case strings.EqualFold(strings.TrimSpace(c.cfg.MessagesAuthStyle), MessagesAuthBearer):
		request.Header.Set("Authorization", "Bearer "+token)
	case strings.EqualFold(strings.TrimSpace(c.cfg.MessagesAuthStyle), MessagesAuthDsh):
		request.Header.Set("x-dsh-auth-token", token)
	case strings.EqualFold(strings.TrimSpace(c.cfg.MessagesAuthStyle), MessagesAuthClaudeOAuth):
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("anthropic-beta", ClaudeOAuthBetaHeaders)
	default:
		request.Header.Set("x-api-key", token)
	}
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	for key, value := range c.cfg.ExtraHeaders {
		request.Header.Set(key, value)
	}
	response, err := c.doRequest(request)
	if err != nil {
		return nil, &ProviderError{Status: 0, Body: err.Error(), Retryable: true}
	}
	return response, nil
}

// readAnthropicStream converts the Messages event stream into ProviderResponses.
//
// usage is accumulated rather than taken from the last event seen, because
// message_start and message_delta may both carry it, either may carry null, and a
// compatibility host can send zero on the first and real counts on the second.
// Assigning rather than adding loses the counts; adding without a guard double
// counts when both events carry the full set.
func (c *StreamingClient) readAnthropicStream(r io.Reader, onDelta func(ProviderResponse)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	// Accumulated by assignment, never by addition. The stream may repeat the
	// counts in message_delta after message_start, and adding the two would report
	// double the tokens, which is the same class of error as the one the usage
	// trust guard exists to catch.
	var usage *UsageInfo
	// sawStop records that a terminal event already carried the usage out.
	//
	// message_stop emits the final delta and the end of the body emits one again,
	// so a well-formed stream reported its tokens twice. The coordinator adds
	// every delta it receives and counts the prompt locally once per request, so
	// the run's reported input landed at exactly 2x ours - and since a real
	// tokenizer counts more than the local len/4 estimate, that pushed a healthy
	// provider past the 2.0 agreement bound and the run was marked untrusted.
	// An untrusted run is not merely noisy: it reports no cost at all and a 0%
	// cache ratio, so the two figures an operator uses to judge a provider both
	// went to zero. Every test here kept only the last usage value, so none of
	// them could see the first one arriving.
	//
	// Both emits are kept. message_stop is the real terminal event, and the
	// post-loop one is the fallback for a body that simply ends without it.
	var sawStop bool
	// Tool input arrives as JSON fragments keyed by the block index, so partial
	// JSON has to be buffered per block rather than appended to one string.
	//
	// The seed and the streamed fragments are kept apart. content_block_start
	// carries input: {} for a tool_use block and input_json_delta then streams
	// the whole object, so writing both into one buffer yields {}{"command":…}:
	// two top-level values, which json.Marshal rejects with "invalid character
	// '{' after top-level value" when the follow-up request is encoded. That is
	// what a tool call on this endpoint did, and the empty string it left in the
	// session is the {} seed with the real arguments discarded.
	toolInput := map[int]*toolInputBuilder{}
	toolName := map[int]string{}
	// The index on the wire is the provider's content-block number, and it is
	// not trustworthy: a Messages API compatibility layer that reuses 0 for
	// every block makes two unrelated tool calls share a key. MergeStreamedToolCalls
	// keys on Index, so a shared index concatenates their arguments and takes
	// the name of whichever block stopped last, which is how a stored call came
	// out as {"command":"ls"}{"limit":40} under the name read. toolSeq hands each
	// tool block a sequence of its own so no two ever collide downstream.
	toolSeq := map[int]int{}
	toolID := map[int]string{}
	nextToolSeq := 0

	// finishToolBlock emits one accumulated tool block and releases it.
	//
	// It is used from content_block_stop, the normal end of a block, and from
	// content_block_start when the index is still held: an endpoint that never
	// sent the stop would otherwise have the next block's input appended to this
	// one's, since both address the same slot.
	finishToolBlock := func(index int, builder *toolInputBuilder) {
		if builder == nil || onDelta == nil {
			return
		}
		name := toolName[index]
		if name == "" {
			delete(toolInput, index)
			delete(toolName, index)
			delete(toolSeq, index)
			delete(toolID, index)
			return
		}
		arguments := builder.arguments()
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		sequence := toolSeq[index]
		identifier := toolID[index]
		delete(toolInput, index)
		delete(toolName, index)
		delete(toolSeq, index)
		delete(toolID, index)
		onDelta(ProviderResponse{ToolCalls: []StreamedToolCall{{
			Index:     sequence,
			ID:        identifier,
			Name:      name,
			Arguments: arguments,
		}}})
	}

	// Thinking blocks must be passed back verbatim on the next request while
	// thinking mode is on; dropping them is a 400 on a strict endpoint. They
	// accumulate here per block index exactly like tool input does, and each
	// completed block is emitted as ReasoningDetails so the session carries
	// what the next request must repeat. The display text still streams
	// through Reasoning alongside, which is unaffected.
	thinking := map[int]*thinkingAccumulator{}

	mergeUsage := func(raw json.RawMessage) {
		if len(raw) == 0 || string(raw) == "null" {
			return
		}
		var incoming UsageInfo
		if json.Unmarshal(raw, &incoming) != nil {
			return
		}
		if usage == nil {
			copied := incoming
			usage = &copied
			return
		}
		// The second event carries the totals, so take it whole when it is
		// complete rather than adding two copies of the same input count.
		if incoming.InputTokens > 0 || incoming.CachedInputTokens > 0 {
			usage.InputTokens = incoming.InputTokens
			usage.CachedInputTokens = incoming.CachedInputTokens
		}
		if incoming.OutputTokens > 0 {
			usage.OutputTokens = incoming.OutputTokens
		}
		if incoming.CacheWriteTokens > 0 {
			usage.CacheWriteTokens = incoming.CacheWriteTokens
		}
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
			ContentBlock struct {
				Type  string `json:"type"`
				Name  string `json:"name"`
				ID    string `json:"id"`
				Data  string `json:"data"`
				Input json.RawMessage
			} `json:"content_block"`
			Message struct {
				ID    string `json:"id"`
				Model string `json:"model"`
			} `json:"message"`
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal([]byte(payload), &event) != nil {
			continue
		}

		switch event.Type {
		case "message_start":
			mergeUsage(event.Usage)
			if onDelta != nil {
				onDelta(ProviderResponse{ResponseID: event.Message.ID, ResponseModel: event.Message.Model})
			}
		case "content_block_start":
			if event.ContentBlock.Type == "thinking" || event.ContentBlock.Type == "redacted_thinking" {
				// A redacted block arrives whole in the start event; a thinking
				// block accumulates through deltas. Both are held until stop so
				// emissions follow wire order.
				thinking[event.Index] = &thinkingAccumulator{kind: event.ContentBlock.Type, data: event.ContentBlock.Data}
			}
			if event.ContentBlock.Type == "tool_use" {
				// The previous block at this index never stopped. Emit it before
				// its input is overwritten, or two calls become one.
				if held, ok := toolInput[event.Index]; ok {
					finishToolBlock(event.Index, held)
				}
				toolName[event.Index] = event.ContentBlock.Name
				toolID[event.Index] = event.ContentBlock.ID
				toolSeq[event.Index] = nextToolSeq
				nextToolSeq++
				// Always a fresh builder: registered even with no input, so a
				// block that never streams a fragment still produces a tool call
				// at content_block_stop. It used to be created only when input
				// was present, and a block with neither input nor fragments
				// emitted nothing, so the call the model made simply disappeared.
				builder := &toolInputBuilder{}
				toolInput[event.Index] = builder
				if len(event.ContentBlock.Input) > 0 {
					builder.seed.Write(event.ContentBlock.Input)
				}
			}
		case "content_block_delta":
			switch event.Delta.Type {
			case "text_delta":
				if onDelta != nil && event.Delta.Text != "" {
					onDelta(ProviderResponse{Content: event.Delta.Text})
				}
			case "thinking_delta":
				if onDelta != nil && event.Delta.Thinking != "" {
					onDelta(ProviderResponse{Reasoning: event.Delta.Thinking})
				}
				if acc, ok := thinking[event.Index]; ok && acc.kind == "thinking" {
					acc.text.WriteString(event.Delta.Thinking)
				}
			case "signature_delta":
				if acc, ok := thinking[event.Index]; ok && acc.kind == "thinking" {
					acc.signature.WriteString(event.Delta.Signature)
				}
			case "input_json_delta":
				builder := toolInput[event.Index]
				if builder == nil {
					builder = &toolInputBuilder{}
					toolInput[event.Index] = builder
				}
				builder.streamed.WriteString(event.Delta.PartialJSON)
				builder.sawStreamed = true
			}
		case "content_block_stop":
			if acc, ok := thinking[event.Index]; ok {
				if block, ok := acc.finalize(); ok && onDelta != nil {
					onDelta(ProviderResponse{ReasoningDetails: block})
				}
				delete(thinking, event.Index)
			}
			if builder, ok := toolInput[event.Index]; ok {
				finishToolBlock(event.Index, builder)
			}
		case "message_delta":
			// Replaces what message_start reported rather than adding to it.
			mergeUsage(event.Usage)
		case "message_stop":
			sawStop = true
			if onDelta != nil {
				onDelta(ProviderResponse{Done: true, Usage: usage})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return &ProviderError{Status: 0, Body: err.Error(), Retryable: true}
	}
	// Only when the stream never sent message_stop. Emitting unconditionally
	// duplicated the usage for every request on this transport.
	if onDelta != nil && !sawStop {
		onDelta(ProviderResponse{Done: true, Usage: usage})
	}
	return nil
}

// anthropicErrorMessage extracts the detail from an error body.
//
// The Messages API puts it under error.message, while a compatibility host may
// answer with the OpenAI shape, so both are read. Returning the whole body when
// neither matches is better than returning nothing, which reads as a bare status.
func anthropicErrorMessage(raw []byte) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		if envelope.Error.Message != "" {
			return envelope.Error.Message
		}
		if envelope.Message != "" {
			return envelope.Message
		}
	}
	text := strings.TrimSpace(string(raw))
	if len(text) > 512 {
		text = text[:512]
	}
	if text == "" {
		return "empty error body"
	}
	return text
}

// UsesAnthropicMessages reports whether a base URL serves the Messages API.
//
// Used to pick a transport for a profile that did not state one, because the two
// hosts that matter are far apart: api.anthropic.com and the MiniMax /anthropic
// suffix both speak Messages, and everything else we support does not.
func UsesAnthropicMessages(model, baseURL string) bool {
	base := strings.ToLower(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if base == "" {
		return false
	}
	return strings.Contains(base, "anthropic") || strings.Contains(base, "minimax.io/anthropic") || strings.Contains(base, "minimaxi.com/anthropic")
}
