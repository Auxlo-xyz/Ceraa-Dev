package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sourceprompt "ceraa/prompt"
)

// The voice section is the base tone layer: it has to sit ahead of the
// autonomy and tool rules, because tone instructions buried after the tool
// catalogue read as an afterthought and the model treats them that way.
// These tests pin the placement, the load-bearing phrases, and the size
// budget, so a later prompt edit cannot quietly demote or bloat it.
func TestVoiceSectionLeadsThePrompt(t *testing.T) {
	text := string(sourceprompt.System)

	voice := strings.Index(text, "<voice>")
	if voice < 0 {
		t.Fatal("embedded prompt has no <voice> section")
	}
	for _, later := range []string{"<autonomy>", "<toolrules>"} {
		if at := strings.Index(text, later); at < 0 || voice > at {
			t.Errorf("<voice> at %d does not precede %s at %d", voice, later, at)
		}
	}
	if strings.Contains(text, "<communication>") {
		t.Error("the old <communication> section is still present beside <voice>")
	}

	for _, want := range []string{
		"sharp colleague",
		"Follow the person's tone and pace",
		"Start with the answer",
		"do not use em dashes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("embedded prompt is missing voice rule %q", want)
		}
	}
}

// Clean-mode Telegram publishes interim prose previews, but only when the
// model emits content text before tool calls. Reasoning-heavy models put
// narration in the thought channel, which clean mode hides, so the prompt
// asks for a brief visible note when substantial work starts or direction
// changes, without forcing a preamble before every obvious follow-on step.
func TestNarrationLinePresent(t *testing.T) {
	text := string(sourceprompt.System)
	want := "- When you start a substantial piece of work, or change direction, say briefly what you are doing and why, in the same turn as the tool calls. Skip the preamble when the next step is obvious or you just explained it. Never end a turn on narration alone."
	if !strings.Contains(text, want) {
		t.Errorf("embedded prompt is missing narration rule %q", want)
	}
	summary := strings.Index(text, "Every tool call carries a summary")
	narration := strings.Index(text, "When you start a substantial piece of work")
	if summary < 0 || narration < summary {
		t.Errorf("narration rule at %d does not follow summary rule at %d", narration, summary)
	}
}

// The prompt rides in the cached prefix of every request, so its size is a
// standing cost. The ceiling leaves room for deliberate edits while making
// accretion a conscious decision rather than drift. Raised from 9500 for
// the plain-language prompt rewrite and its refusal and uncertainty
// guidance, after cutting the browser action catalogue and tightening
// tool-rule shorthand; the coordinator ratchet records the trade.
func TestPromptStaysWithinSizeBudget(t *testing.T) {
	const maxPromptBytes = 11500
	if got := len(sourceprompt.System); got > maxPromptBytes {
		t.Errorf("embedded prompt is %d bytes, over the %d byte budget", got, maxPromptBytes)
	}
}

// The binary embeds prompt/system.txt.gz, not the text file, so editing the
// text without regenerating the gzip ships the old prompt. Comparing the
// embedded bytes against the source file makes that drift a test failure
// instead of a release surprise.
func TestEmbeddedPromptMatchesSourceText(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(sourceprompt.System) != string(source) {
		t.Errorf("embedded prompt differs from prompt/system.txt (%d vs %d bytes); regenerate prompt/system.txt.gz",
			len(sourceprompt.System), len(source))
	}
}
