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
		"Match the user's register",
		"Lead with the outcome",
		"no em dashes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("embedded prompt is missing voice rule %q", want)
		}
	}
}

// The prompt rides in the cached prefix of every request, so its size is a
// standing cost. The ceiling leaves room for deliberate edits while making
// accretion a conscious decision rather than drift.
func TestPromptStaysWithinSizeBudget(t *testing.T) {
	const maxPromptBytes = 9000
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
