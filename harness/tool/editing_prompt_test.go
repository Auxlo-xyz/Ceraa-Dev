package tool

import (
	systemprompt "ceraa/internal/prompt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The prompt and the edit tools drifted apart once: edit_line had grown an
// occurrence argument and named its match lines, while the prompt still said
// "unique" and "matches twice". The model reads the prompt, the tool
// description, and the schema, so the three are checked against each other
// here: every shape the prompt tells the model to send must be a shape the
// registered edit tool accepts, and the exact-once rule the prompt states
// must be the rule the description states. The phrasing pins are exact
// because the model literally reads this text; they are labelled as such.
func TestThePromptDescribesTheEditToolsAsTheyBehave(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)

	edit, ok := DefaultRegistry().Get("edit")
	if !ok {
		t.Fatal("edit is not registered, so the prompt describes a tool the model cannot call")
	}
	// Exact-phrasing pins (model-read text): the two call shapes and the
	// exact-once rule.
	for _, want := range []string{
		"One change: path+old_text+new_text",
		"many in one file: path+edits list",
		"Text must match exactly once",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt no longer tells the model %q", want)
		}
	}
	if !strings.Contains(edit.Description(), "match exactly once") {
		t.Errorf("edit description %q dropped the exact-once rule the prompt states", edit.Description())
	}
	// Behaviour: both shapes the prompt advertises must translate, and a
	// shape with neither must be refused rather than silently accepted.
	if _, err := edit.Translate(map[string]any{"path": "f.txt", "old_text": "a", "new_text": "b"}); err != nil {
		t.Errorf("the single-change shape the prompt advertises does not translate: %v", err)
	}
	if _, err := edit.Translate(map[string]any{"path": "f.txt", "edits": []any{
		map[string]any{"old_text": "a", "new_text": "b"},
	}}); err != nil {
		t.Errorf("the edits-list shape the prompt advertises does not translate: %v", err)
	}
	if _, err := edit.Translate(map[string]any{"path": "f.txt"}); err == nil {
		t.Error("edit accepted a call with no old_text and no edits; the exact-once rule has nothing to bind to")
	}
	// The schema the model reads must declare the fields the prompt names,
	// including occurrence inside an edits record.
	props, _ := edit.Schema()["properties"].(map[string]any)
	for _, field := range []string{"path", "old_text", "new_text", "edits"} {
		if _, present := props[field]; !present {
			t.Errorf("edit schema does not declare %q, which the prompt tells the model to send", field)
		}
	}
	edits, _ := props["edits"].(map[string]any)
	items, _ := edits["items"].(map[string]any)
	record, _ := items["properties"].(map[string]any)
	if _, present := record["occurrence"]; !present {
		t.Error("edit schema edits record does not declare occurrence")
	}
}

// The steering away from shell editing is the reason the edit tools exist, and
// sed silently succeeding on no match is the specific hazard.
//
// The owner rewrote this line to a flat prohibition ("strictly never with shell
// redirection or sed") and dropped the reason clause with it, deliberately, so
// the literal "not with shell redirection or sed" and the "silent corruption"
// phrase are no longer asserted. What is still asserted is the shape of the
// rule: the edit tools are named, and shell editing is forbidden in words. The
// regression this must not miss is bash being named as the way to edit.
func TestThePromptStillSteersEditingAwayFromShell(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	if !strings.Contains(prompt, "never shell redirection or sed") {
		t.Error("the prompt no longer forbids sed and shell redirection")
	}
	for _, tool := range []string{"write", "edit"} {
		if !strings.Contains(prompt, tool) {
			t.Errorf("the prompt no longer names %s as an edit tool", tool)
		}
	}
	if strings.Contains(prompt, "bash is the default for running, inspecting and editing") {
		t.Error("the prompt makes bash the default for editing again")
	}
}

// The prompt line that closes the trimmed-read loop, and the offload notice it
// refers to, are the only things standing between the model and re-reading a
// large file until it runs out of context.
//
// A real session read a 21,536-byte file five times looking for a route
// registration at line 155, received only the last 4,000 bytes each time, and
// solved it with grep for 1,849 bytes. Nothing told it that was the cheaper move.
func TestThePromptRoutesLargeFileLookupsToGrep(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	// Exact-phrasing pins (model-read text): grep routing is a prompt
	// behaviour, so the routing instruction itself is the subject. Deleting
	// the rg line or the output cap must fail here, not pass on the section
	// header surviving.
	for _, want := range []string{
		"Search with rg -n in bash",
		"cap with | head -80",
		"rg respects .gitignore",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the prompt no longer routes large-file lookups to grep: missing %q", want)
		}
	}
	if strings.Contains(text, "Search with grep") {
		t.Error("the prompt routes search to plain grep again instead of rg")
	}
}

// Ranged read exists because a real session reached for `sed -n` to look at three
// specific regions of a 21,536-byte file, and again to reach the top of a trimmed
// file it could not otherwise see. Both cost a shell round trip and the shell
// tool's smaller output cap.
//
// The prompt has to name it, or a capability that exists is one the model has no
// reason to reach for.
func TestThePromptNamesRangedReadRatherThanSed(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "prompt", "system.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "read (with offset and limit)") {
		t.Error("the prompt does not tell the model that read can return part of a file")
	}
	if !strings.Contains(text, "sed to read or edit") {
		t.Error("the prompt does not steer the model away from the sed workaround")
	}
	// Resolved, because placeholders are not what the model reads; none may
	// survive into the shipped prompt.
	resolved := systemprompt.Resolve(text)
	if strings.Contains(resolved, "{{") {
		t.Error("a placeholder did not resolve, so the model would be told to read a placeholder path")
	}
	// ripgrep respects .gitignore, so the model must be told not to exclude by
	// hand. Without it, it repeats --exclude-dir on every call, which is what the
	// previous grep-based line existed to prevent.
	if !strings.Contains(resolved, "respects .gitignore") {
		t.Error("the search guidance does not say ripgrep already skips ignored directories")
	}
}
