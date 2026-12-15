package prompt

import (
	"fmt"
	"os"
	"strings"

	"ceraa/internal/config"
	sourceprompt "ceraa/prompt"
)

// System is the system prompt handed to the model.
//
// The release contains this prompt in the binary. It has no runtime override.
var System string

// degraded is used only as a defensive guard if the embedded asset is empty.
const degraded = "Your name is Ceraa, a coding agent for software engineering."

// SystemPromptPath is the source path used by the repository and override docs.
const SystemPromptPath = "prompt/system.txt"

func init() {
	System = load()
}

// load always uses the prompt embedded in the binary. Prompt text is a
// performance-critical part of Ceraa's behavior, so it has one authoritative
// released form and cannot be replaced through an environment variable.
func load() string {
	if len(strings.TrimSpace(string(sourceprompt.System))) > 0 {
		return resolvePlaceholders(string(sourceprompt.System), "embedded prompt")
	}
	fmt.Fprintln(os.Stderr, "ceraa: embedded system prompt is empty; using a minimal fallback.")
	return degraded
}

// searchLine is the literal-search instruction, and it is static.
const searchLine = `Use rg, which is provisioned for you: rg -n "pattern" PATH to find a literal with line ` +
	`numbers, rg --files PATH to list files, and -g to filter by type such as -g "*.ts". It respects ` +
	`.gitignore, so do not exclude directories by hand.`

// resolvePlaceholders fills the prompt's placeholders from the same sources
// the rest of the program reads, so the prompt cannot name a place the code
// does not look. {{NOTES_DIR}} is the case that bit: the prompt hardcoded
// the legacy /workspace/ceraa/notes while config.NotesDir prefers the
// data-dir location once it exists, so model-written notes could land where
// note matching never looks. Resolving from config.NotesDir at load makes
// the prompt and the matcher agree by construction. The value is resolved
// once per process, with the rest of the prompt, so the cached prefix stays
// stable for the life of the process.
func resolvePlaceholders(text, source string) string {
	resolved := strings.ReplaceAll(text, "{{SEARCH}}", searchLine)
	resolved = strings.ReplaceAll(resolved, "{{NOTES_DIR}}", config.NotesDir())
	if strings.Contains(resolved, "{{") {
		fmt.Fprintf(os.Stderr,
			"ceraa: %s still contains an unresolved placeholder after substitution; check the spelling.\n", source)
	}
	return resolved
}

func Resolve(text string) string { return resolvePlaceholders(text, SystemPromptPath) }
