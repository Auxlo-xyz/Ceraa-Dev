package telegram

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// describeToolRequest renders a tool call for a human deciding whether to allow
// it.
//
// Rendering the arguments with fmt is unusable in practice: arguments arrive as
// a map, so the default formatting produces Go's map syntax, and a single
// content field then dumps an entire file into the chat. The point of the prompt
// is to let someone judge the call at a glance, so only the identifying fields
// are shown, and every value is bounded.
func describeToolRequest(tool string, args any) string {
	fields := toolArgFields(args)
	if len(fields) == 0 {
		if value := strings.TrimSpace(scalarText(args)); value != "" {
			return value
		}
		return "no arguments"
	}

	// A few tools have one field that fully identifies the call. The
	// other fields are still listed below it: showing only the primary
	// hid the rest of the call (a bash cwd, a write's other args) from
	// the person approving it.
	var head string
	if primary, ok := primaryToolArg(tool); ok {
		if value := strings.TrimSpace(fields[primary]); value != "" {
			if size, isSize := payloadSizeField(tool); isSize {
				head = fmt.Sprintf("%s\n%s (%s, sha256 %s)", primary, truncateRunes(value, 400), sizeLabel(fields[size]), shortHash(fields[size]))
			} else {
				head = primary + ": " + truncateRunes(value, 400)
			}
			delete(fields, primary)
			if size, isSize := payloadSizeField(tool); isSize {
				delete(fields, size)
			}
		}
	}

	keys := make([]string, 0, len(fields))
	for key := range fields {
		if key == "summary" {
			continue // model-written gloss, not part of the call
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys)+1)
	if head != "" {
		lines = append(lines, head)
	}
	for _, key := range keys {
		lines = append(lines, fmt.Sprintf("%s: %s", key, truncateRunes(fields[key], 200)))
	}
	if len(lines) == 0 {
		return "no arguments"
	}
	return strings.Join(lines, "\n")
}

// payloadSizeFields are the keys whose value is a payload rather than an
// identifier. Their size is reported instead of their content.
var payloadSizeFields = map[string]string{
	"write":           "content",
	"edit_line":       "new_text",
	"batch_edit_file": "edits",
	"bash":            "",
	"webfetch":        "",
}

// primaryToolArg names the one argument that identifies a call for a tool, and
// whether that tool also carries a payload worth sizing.
func primaryToolArg(tool string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash":
		return "command", true
	case "read", "write":
		return "path", true
	case "edit_line", "batch_edit_file":
		return "path", true
	case "webfetch":
		return "url", false
	// glob, ls and grep are no longer registered, but stored sessions still
	// contain calls to them, and this renders history as well as live prompts.
	case "glob", "ls":
		return "path", true
	case "grep":
		return "pattern", true
	}
	return "", false
}

// payloadSizeField reports the payload argument for a tool, if it has one.
func payloadSizeField(tool string) (string, bool) {
	field, ok := payloadSizeFields[strings.ToLower(strings.TrimSpace(tool))]
	return field, ok && field != ""
}

func sizeLabel(content string) string {
	length := utf8.RuneCountInString(content)
	if length == 0 {
		return "empty"
	}
	unit := "chars"
	return fmt.Sprintf("%d %s", length, unit)
}

// toolArgFields flattens arguments into string form, accepting both the map form
// used by tool calls and a raw string.
func toolArgFields(args any) map[string]string {
	switch typed := args.(type) {
	case nil:
		return nil
	case map[string]any:
		fields := make(map[string]string, len(typed))
		for key, value := range typed {
			fields[key] = scalarText(value)
		}
		return fields
	case map[string]string:
		fields := make(map[string]string, len(typed))
		for key, value := range typed {
			fields[key] = value
		}
		return fields
	case string:
		return map[string]string{"input": typed}
	}
	if text := scalarText(args); text != "" {
		return map[string]string{"input": text}
	}
	return nil
}

// scalarText renders one argument value as a single line. Structured values fall
// back to compact JSON so a nested object is still legible.
func scalarText(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		return fmt.Sprintf("%t", typed)
	case float64:
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", typed), "0"), ".")
	case int, int64, float32:
		return fmt.Sprintf("%d", typed)
	case []any, map[string]any:
		if encoded, err := json.Marshal(typed); err == nil {
			return string(encoded)
		}
		return fmt.Sprintf("%v", typed)
	}
	return fmt.Sprintf("%v", value)
}

// truncateRunes bounds a rendered value for an approval prompt. A
// head-only cut hid the tail of a long command, which is where an
// exfiltration or destructive suffix rides: the approver saw a benign
// prefix and approved the whole. A truncated value shows its head, its
// tail, its full length and a hash, so what is approved is what runs.
func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	head := limit / 2
	tail := limit - head
	return fmt.Sprintf("%s …[%d chars total, sha256 %s]… %s",
		string(runes[:head]), len(runes), shortHash(value), string(runes[len(runes)-tail:]))
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:6])
}

// summariseToolRequest wraps the rendered arguments for a Markdown message,
// quoting each line so a path or command is not reflowed by the chat client.
func summariseToolRequest(tool string, args any) string {
	described := describeToolRequest(tool, args)
	lines := strings.Split(described, "\n")
	for i, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines[i] = "`" + trimmed + "`"
		}
	}
	return strings.Join(lines, "\n")
}
