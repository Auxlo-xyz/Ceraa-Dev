package llm

import (
	"strings"
	"testing"
)

// The defect this replaces: the marker was written onto the request body, a field
// no API reads, so explicit mode returned 200 and cached nothing.
// bigSystem returns a system prompt over the provider's minimum cacheable size,
// with a seam splitting stable text from volatile text.
func bigSystem() (string, int) {
	stable := strings.Repeat("stable token ", 800) // ~2600 tokens
	volatile := "<current-date>\nToday is 2026-09-27.\n</current-date>"
	return stable + "\n\n" + volatile, len(stable) + 2
}

func TestExplicitModeMarksContentBlocksNotTheEnvelope(t *testing.T) {
	body := map[string]any{}
	system, seam := bigSystem()
	msgs := []map[string]any{
		{"role": "system", "content": system},
		{"role": "user", "content": "hello"},
	}
	body["messages"] = msgs
	applyCacheBreakpoints(msgs, ProviderConfig{PromptCacheMode: "explicit"}, seam, 0)

	if _, present := body["cache_control"]; present {
		t.Error("cache_control was written to the request envelope, where nothing reads it")
	}
	blocks, ok := msgs[0]["content"].([]any)
	if !ok || len(blocks) == 0 {
		t.Fatalf("system content was not converted to blocks: %#v", msgs[0]["content"])
	}
	if _, marked := blocks[0].(map[string]any)["cache_control"]; !marked {
		t.Error("no breakpoint on the system block")
	}
}

// Providers discard a breakpoint below their minimum cacheable size. The system
// prompt here is about 860 tokens, under the 1,024 floor, so marking it alone
// would be silently dropped and read as "explicit mode does not help".
func TestASubMinimumBlockIsNotMarked(t *testing.T) {
	small := strings.Repeat("word ", 100) // well under the minimum
	blocks := SystemBlocks(small, len(small), CacheTTL5m)
	if len(blocks) != 1 {
		t.Fatalf("got %d blocks, want 1", len(blocks))
	}
	if _, marked := blocks[0]["cache_control"]; marked {
		t.Error("a block under the provider minimum was marked and will be discarded")
	}
	if blocks[0]["text"] != small {
		t.Error("the text was altered when the breakpoint was skipped")
	}
}

// The stable prefix is never dropped. A stable head under the provider minimum
// still travels as an unmarked block, so the volatile tail is never the sole
// block and no downstream fallback can ever mark it.
func TestASubMinimumStablePrefixIsNeverDropped(t *testing.T) {
	stable := strings.Repeat("word ", 100) // well under the minimum
	volatile := "\n\n<current-date>Today</current-date>"
	system := stable + volatile

	blocks := SystemBlocks(system, len(stable), CacheTTL5m)
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks, want the stable head and the volatile tail: %v", len(blocks), blocks)
	}
	for i, block := range blocks {
		if _, marked := block["cache_control"]; marked {
			t.Errorf("block %d is marked; a sub-minimum head and its volatile tail travel unmarked: %v", i, block)
		}
	}
	if got := FlattenBlocks(blocks); got != system {
		t.Errorf("flattened text changed:\n got %q\nwant %q", got, system)
	}
}

// The conversation is where the tokens are, so the breakpoint that matters is on
// the last message of the history, not on the system prompt.
func TestTheLastStableMessageIsMarked(t *testing.T) {
	msgs := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "first"},
		{"role": "assistant", "content": "second"},
		{"role": "user", "content": "third"},
	}
	markLastStableMessage(msgs, CacheTTL5m, 0)
	last := msgs[3]["content"].([]any)[0].(map[string]any)
	if _, marked := last["cache_control"]; !marked {
		t.Error("the final message carries no breakpoint, so the conversation is never cached")
	}
	if _, isString := msgs[1]["content"].(string); !isString {
		t.Error("an earlier message was marked; the prefix must close at the last one")
	}
}

// A volatile per-request suffix rides the end of the request as its own user
// turn and changes every run, so the conversation breakpoint must sit below
// it: the newest stable message is what the breakpoint pins.
func TestTheEphemeralTailIsNotMarked(t *testing.T) {
	msgs := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "first"},
		{"role": "assistant", "content": "second"},
		{"role": "user", "content": "third"},
		{"role": "user", "content": "compaction instruction: 2 tool calls, 4 turns, 12% budget"},
	}
	// applyCacheControl converts a string body into a block array only when it
	// marks, so a message still carrying plain-string content is unmarked.
	markedOn := func(msg map[string]any) bool {
		content, ok := msg["content"].([]any)
		if !ok || len(content) == 0 {
			return false
		}
		_, ok = content[len(content)-1].(map[string]any)["cache_control"]
		return ok
	}

	markLastStableMessage(msgs, CacheTTL5m, 1)
	if markedOn(msgs[4]) {
		t.Error("the ephemeral footer was marked, so every run re-caches it")
	}
	if !markedOn(msgs[3]) {
		t.Error("the last stable message carries no breakpoint; the walk stopped short")
	}
	if markedOn(msgs[2]) {
		t.Error("an older message was marked; one breakpoint already covers it")
	}

	// A count larger than the history leaves nothing to mark and must not
	// panic or wrap around.
	markLastStableMessage(msgs, CacheTTL5m, 99)
	if markedOn(msgs[0]) {
		t.Error("an oversized tail count walked past the start of the history")
	}
}

// Auto mode is the default for every provider, and block arrays change the request
// shape, so auto must leave the body byte-identical to what it always sent.
func TestAutoModeLeavesTheBodyUntouched(t *testing.T) {
	msgs := []map[string]any{{"role": "system", "content": "plain string"}}
	applyCacheBreakpoints(msgs, ProviderConfig{PromptCacheMode: "auto"}, 4, 0)
	if _, ok := msgs[0]["content"].(string); !ok {
		t.Errorf("auto mode reshaped the system content: %#v", msgs[0]["content"])
	}
}

// The newline rule is what makes a split invisible: blocks must reconcatenate to
// the same bytes, or a provider that ignores the marker sees a different prompt
// and every other comparison in this file is meaningless.
func TestFlattenBlocksReproducesTheOriginalText(t *testing.T) {
	original, seam := bigSystem()
	blocks := SystemBlocks(original, seam, CacheTTL5m)
	if len(blocks) < 2 {
		t.Fatalf("expected a split, got %d block(s)", len(blocks))
	}
	if got := FlattenBlocks(blocks); got != original {
		t.Errorf("flattened text changed:\n got %q\nwant %q", got, original)
	}
}

// Every block but the last is newline-terminated, so each breakpoint covers a
// self-terminating byte range that nothing appended later can disturb.
func TestEveryBlockButTheLastIsNewlineTerminated(t *testing.T) {
	original, seam := bigSystem()
	blocks := SystemBlocks(original, seam, CacheTTL5m)
	for i := 0; i < len(blocks)-1; i++ {
		text, _ := blocks[i]["text"].(string)
		if !strings.HasSuffix(text, "\n") {
			t.Errorf("block %d is not newline-terminated: %q", i, text)
		}
	}
}

// A typo must not be forwarded: an unrecognised TTL is either rejected by the API
// or, worse, accepted as something other than what was intended.
func TestParseCacheTTLRejectsUnknownValues(t *testing.T) {
	if _, err := ParseCacheTTL("1 hour"); err == nil {
		t.Error("an unparseable TTL was accepted")
	}
	if _, err := ParseCacheTTL("2h"); err == nil {
		t.Error("an unsupported TTL was accepted")
	}
	if _, err := ParseCacheTTL("24h"); err != nil {
		t.Error("the 24h retention window was rejected")
	}
	if got, err := ParseCacheTTL("1H"); err != nil || got != CacheTTL1h {
		t.Errorf("ParseCacheTTL(1H) = %q, %v; want 1h, nil", got, err)
	}
	if got, err := ParseCacheTTL(""); err != nil || got != CacheTTL5m {
		t.Errorf("an empty TTL should mean the 5m default, got %q, %v", got, err)
	}
}

// A 1-hour write costs 2x base input against 1.25x for 5m, so it is only sent when
// explicitly asked for.
func TestOneHourTTLCarriesItsPremium(t *testing.T) {
	system, seam := bigSystem()
	five := SystemBlocks(system, seam, CacheTTL5m)
	one := SystemBlocks(system, seam, CacheTTL1h)
	control := five[0]["cache_control"].(map[string]any)
	if _, present := control["ttl"]; present {
		t.Error("the 5m default should not carry an explicit ttl")
	}
	if got := one[0]["cache_control"].(map[string]any)["ttl"]; got != "1h" {
		t.Errorf("ttl = %v, want 1h", got)
	}
}
