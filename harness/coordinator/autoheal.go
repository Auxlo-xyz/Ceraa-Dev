package coordinator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"

	"ceraa/harness/llm"
	"ceraa/harness/tool"
)

// Tool-call auto-heal: a degrading model sometimes emits tool calls as
// malformed text blocks instead of structured calls. Salvage exactly one
// unambiguous, schema-valid call; anything ambiguous or uncertain is
// stripped and re-asked. Stripping happens only on the live turn before
// its first persist: cached history is never rewritten retroactively,
// because that would invalidate the prompt cache prefix. Old pseudo noise
// already persisted leaves only at a fold epoch, like everything else.

var (
	invokePattern = regexp.MustCompile(`(?is)<(?:antml:)?invoke\s+name="([a-zA-Z0-9_.-]+)"\s*>(.*?)</(?:antml:)?invoke>`)
	invokeOpen    = regexp.MustCompile(`(?is)<(?:antml:)?invoke\s+name="([a-zA-Z0-9_.-]+)"\s*>(.*)`)
	paramPattern  = regexp.MustCompile(`(?is)<(?:antml:)?parameter\s+name="([a-zA-Z0-9_.-]+)"\s*>(.*?)</(?:antml:)?parameter>`)
	toolCallJSON  = regexp.MustCompile(`(?is)<tool_call>\s*(\{.*?\})\s*(?:</tool_call>|</function>|$)`)
	pseudoNoise   = regexp.MustCompile(`(?is)<(?:antml:)?function_calls>.*?(?:</(?:antml:)?function_calls>|$)|<tool_call>.*?(?:</tool_call>|</function>|$)|</?(?:antml:)?(?:function_calls|invoke|parameter|tool_call|function)[^>]*>`)
)

type salvage struct {
	call      llm.StreamedToolCall
	certain   bool // balanced tags and valid JSON, nothing repaired
	found     bool
	ambiguous bool
}

func callFingerprint(name, arguments string) string {
	var args map[string]any
	canonical := arguments
	if json.Unmarshal([]byte(arguments), &args) == nil {
		if encoded, err := json.Marshal(args); err == nil {
			canonical = string(encoded)
		}
	}
	sum := sha256.Sum256([]byte(name + "\x00" + canonical))
	return hex.EncodeToString(sum[:16])
}

// dedupeCalls drops exact duplicate calls within one batch by fingerprint.
func dedupeCalls(calls []llm.StreamedToolCall) []llm.StreamedToolCall {
	seen := map[string]bool{}
	out := calls[:0]
	for _, call := range calls {
		fp := callFingerprint(call.Name, call.Arguments)
		if seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, call)
	}
	return out
}

func stripPseudoNoise(text string) string {
	return strings.TrimSpace(pseudoNoise.ReplaceAllString(text, ""))
}

func containsPseudoCall(text string) bool {
	return strings.Contains(text, "<invoke") || strings.Contains(text, "antml:invoke") ||
		strings.Contains(text, "<tool_call") || strings.Contains(text, "<function_calls") ||
		llm.ContainsTextToolCall(text)
}

func parseParamValue(raw string) any {
	raw = strings.TrimSpace(raw)
	var value any
	if json.Unmarshal([]byte(raw), &value) == nil {
		return value
	}
	return raw
}

// salvagePseudoCall extracts candidates, dedupes by fingerprint, and
// returns one only when exactly one unique call remains.
func salvagePseudoCall(text string) salvage {
	type candidate struct {
		call    llm.StreamedToolCall
		certain bool
	}
	var candidates []candidate
	for _, m := range invokePattern.FindAllStringSubmatch(text, -1) {
		args := map[string]any{}
		for _, p := range paramPattern.FindAllStringSubmatch(m[2], -1) {
			args[p[1]] = parseParamValue(p[2])
		}
		encoded, _ := json.Marshal(args)
		candidates = append(candidates, candidate{llm.StreamedToolCall{Name: m[1], Arguments: string(encoded)}, true})
	}
	if len(candidates) == 0 {
		if m := invokeOpen.FindStringSubmatch(text); m != nil {
			args := map[string]any{}
			for _, p := range paramPattern.FindAllStringSubmatch(m[2], -1) {
				args[p[1]] = parseParamValue(p[2])
			}
			encoded, _ := json.Marshal(args)
			candidates = append(candidates, candidate{llm.StreamedToolCall{Name: m[1], Arguments: string(encoded)}, false})
		}
	}
	for _, m := range toolCallJSON.FindAllStringSubmatch(text, -1) {
		raw := m[1]
		certain := json.Valid([]byte(raw)) && strings.Contains(m[0], "</tool_call>")
		if repaired, changed := llm.RepairToolArgumentsJSON(raw); changed {
			raw = repaired
			certain = false
		}
		var envelope struct {
			Name      string          `json:"name"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
			Args      json.RawMessage `json:"args"`
		}
		if json.Unmarshal([]byte(raw), &envelope) != nil {
			continue
		}
		name := envelope.Name
		if name == "" {
			name = envelope.Tool
		}
		args := envelope.Arguments
		if len(args) == 0 {
			args = envelope.Args
		}
		if name == "" || len(args) == 0 {
			continue
		}
		candidates = append(candidates, candidate{llm.StreamedToolCall{Name: name, Arguments: string(args)}, certain})
	}
	unique := map[string]candidate{}
	for _, c := range candidates {
		fp := callFingerprint(c.call.Name, c.call.Arguments)
		if prior, ok := unique[fp]; !ok || (c.certain && !prior.certain) {
			unique[fp] = c
		}
	}
	if len(unique) == 0 {
		return salvage{}
	}
	if len(unique) > 1 {
		return salvage{found: true, ambiguous: true}
	}
	for _, c := range unique {
		return salvage{call: c.call, certain: c.certain, found: true}
	}
	return salvage{}
}

// validateSalvage checks the salvaged call against the registry schema and
// the mutating safety line: an uncertain (repaired) mutating call never
// executes from salvage; the model must reissue it cleanly.
func (r *Runner) validateSalvage(s salvage) (salvage, bool) {
	name := canonicalToolName(r.reg, s.call.Name)
	t, ok := r.reg.Get(name)
	if !ok {
		return s, false
	}
	var args map[string]any
	if json.Unmarshal([]byte(s.call.Arguments), &args) != nil || args == nil {
		return s, false
	}
	repairToolArguments(name, args)
	if tool.ValidateArguments(t.Schema(), args) != nil {
		// Summary is harness-injected for most tools; a salvaged call
		// without one still passes through prepareTools repair. Only
		// reject when a non-summary field is the problem.
		if _, hasSummary := args["summary"]; !hasSummary {
			args["summary"] = "Continuing the task"
			if tool.ValidateArguments(t.Schema(), args) != nil {
				return s, false
			}
		} else {
			return s, false
		}
	}
	if !s.certain && !tool.ReadOnly(name) {
		return s, false
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return s, false
	}
	s.call.Name = name
	s.call.Arguments = string(encoded)
	return s, true
}
