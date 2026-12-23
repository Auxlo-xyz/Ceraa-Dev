package coordinator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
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
	invokePattern = regexp.MustCompile(`(?is)<(?:antml:)?invoke\s+name\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?\s*>(.*?)</(?:antml:)?invoke>`)
	invokeOpen    = regexp.MustCompile(`(?is)<(?:antml:)?invoke\s+name\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?\s*>(.*)`)
	// The live malformity's second shape: <function=bash> wrapping the
	// same <parameter name="..."> body, closed by </function>.
	functionPattern = regexp.MustCompile(`(?is)<function\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?\s*>(.*?)</function>`)
	paramPattern    = regexp.MustCompile(`(?is)<(?:antml:)?parameter\s+name\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?\s*>(.*?)</(?:antml:)?parameter>`)
	// SQML shape seen live: <|SQML| calls> wrapping
	// <|SQML| invoke name="bash"> with parameters carrying extra
	// attributes, e.g. <|SQML| parameter name="task" string="true">.
	sqmlInvokePattern = regexp.MustCompile(`(?is)<\|[SD]QML\|\s*invoke\s+name\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?[^>]*>(.*?)</\|[SD]QML\|\s*invoke>`)
	sqmlInvokeOpen    = regexp.MustCompile(`(?is)<\|[SD]QML\|\s*invoke\s+name\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?[^>]*>(.*)`)
	sqmlParamPattern  = regexp.MustCompile(`(?is)<\|[SD]QML\|\s*parameter\s+name\s*=\s*["']?([a-zA-Z0-9_.-]+)["']?([^>]*)>(.*?)</\|[SD]QML\|\s*parameter>`)
	toolCallJSON      = regexp.MustCompile(`(?is)<tool_call>\s*(\{.*?\})\s*(?:</tool_call>|</function>|$)`)
	// Whole blocks first, bodies included: stripping only the tags left
	// the parameter bodies behind as prose, which kept poisoning the
	// next turn. Stray tags are the last alternative.
	pseudoNoise = regexp.MustCompile("(?is)<\\|[SD]QML\\|\\s*calls>.*?(?:</\\|[SD]QML\\|\\s*calls>|$)|<\\|[SD]QML\\|\\s*invoke\\s+name\\s*=\\s*[\"']?[^\"'>\\s]*[\"']?[^>]*>.*?(?:</\\|[SD]QML\\|\\s*invoke>|$)|<\\|[SD]QML\\|\\s*parameter\\s+name\\s*=\\s*[\"']?[^\"'>\\s]*[\"']?[^>]*>.*?(?:</\\|[SD]QML\\|\\s*parameter>|$)|</?\\|[SD]QML\\|[^>]*>|<(?:antml:)?function_calls>.*?(?:</(?:antml:)?function_calls>|$)|<tool_call>.*?(?:</tool_call>|</function>|$)|<function\\s*=[^>]*>.*?(?:</function>|$)|<(?:antml:)?invoke\\s+name\\s*=\\s*[\"']?[^\"'>\\s]*[\"']?\\s*>.*?(?:</(?:antml:)?invoke>|$)|<(?:antml:)?parameter\\s+name\\s*=\\s*[\"']?[^\"'>\\s]*[\"']?\\s*>.*?(?:</(?:antml:)?parameter>|$)|</?(?:antml:)?(?:function_calls|invoke|parameter|tool_call|function)[^>]*>")
)

type salvage struct {
	call      llm.StreamedToolCall
	calls     []llm.StreamedToolCall // every unique candidate, deduped, in order
	certain   bool                   // balanced tags and valid JSON, nothing repaired
	found     bool
	ambiguous bool
}

func callFingerprint(name, arguments string) string {
	var args map[string]any
	canonical := arguments
	if json.Unmarshal([]byte(arguments), &args) == nil {
		// Summary is a model-written label, not work identity: the same
		// call reworded is the same call. Strip it at the top level and
		// inside run_batch sub-calls, nowhere deeper, so a tool whose
		// real argument is named summary nested in data keeps it.
		delete(args, "summary")
		if calls, ok := args["calls"].([]any); ok {
			for _, entry := range calls {
				if call, ok := entry.(map[string]any); ok {
					delete(call, "summary")
					if inner, ok := call["arguments"].(map[string]any); ok {
						delete(inner, "summary")
					}
				}
			}
		}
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
	return strings.TrimSpace(pseudoNoise.ReplaceAllString(fencedToolJSON.ReplaceAllString(text, ""), ""))
}

// collapseRepeatedProse handles the plain-text sibling of pseudo-call
// repetition: a degrading model repeats the same prose lines, short
// sentences, or multi-line blocks dozens of times, and the screenful
// persisted verbatim poisons later turns exactly like pseudo noise did.
// Only extreme repetition collapses, so ordinary lists, tables, and
// code with a few repeated lines pass through untouched. Like pseudo
// stripping it runs on the live turn before first persist, so cached
// history is never rewritten.
func collapseRepeatedProse(text string) (string, bool) {
	if collapsed, ok := collapseRepeatedLines(text); ok {
		return collapsed, true
	}
	if collapsed, ok := collapseRepeatedBlocks(text); ok {
		return collapsed, true
	}
	return collapseRepeatedSentences(text)
}

func normalizedLine(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

func collapseRepeatedLines(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	counts := map[string]int{}
	counted := 0
	for _, line := range lines {
		key := normalizedLine(line)
		if len(key) < 12 {
			continue
		}
		counts[key]++
		counted++
	}
	extra, maxRepeat := 0, 0
	for _, n := range counts {
		extra += n - 1
		if n > maxRepeat {
			maxRepeat = n
		}
	}
	if maxRepeat < 6 && !(extra >= 20 && counted > 0 && extra*2 >= counted) {
		return text, false
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		key := normalizedLine(line)
		if len(key) >= 12 {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n")), true
}

// collapseRepeatedBlocks catches a 2 to 4 line block cycling whole,
// where each line alone repeats too few times for the line rule.
func collapseRepeatedBlocks(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	for size := 2; size <= 4; size++ {
		if len(lines) < size*4 {
			continue
		}
		counts := map[string]int{}
		keys := make([]string, 0, len(lines)-size+1)
		for i := 0; i+size <= len(lines); i++ {
			var parts []string
			chars := 0
			for _, line := range lines[i : i+size] {
				key := normalizedLine(line)
				parts = append(parts, key)
				chars += len(key)
			}
			key := strings.Join(parts, "\x00")
			if chars < 24 {
				key = ""
			}
			keys = append(keys, key)
			if key != "" {
				counts[key]++
			}
		}
		looping := ""
		for key, n := range counts {
			if n >= 4 {
				looping = key
				break
			}
		}
		if looping == "" {
			continue
		}
		seen := false
		out := make([]string, 0, len(lines))
		for i := 0; i < len(lines); {
			if i < len(keys) && keys[i] == looping {
				if !seen {
					out = append(out, lines[i:i+size]...)
					seen = true
				}
				i += size
				continue
			}
			out = append(out, lines[i])
			i++
		}
		return strings.TrimSpace(strings.Join(out, "\n")), true
	}
	return text, false
}

// collapseRepeatedSentences catches one sentence cycling inside a
// paragraph, where line structure never repeats.
func collapseRepeatedSentences(text string) (string, bool) {
	parts := splitSentences(text)
	if len(parts) < 6 {
		return text, false
	}
	counts := map[string]int{}
	for _, part := range parts {
		key := normalizedLine(part)
		if len(key) >= 12 {
			counts[key]++
		}
	}
	maxRepeat := 0
	for _, n := range counts {
		if n > maxRepeat {
			maxRepeat = n
		}
	}
	if maxRepeat < 6 {
		return text, false
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range parts {
		key := normalizedLine(part)
		if len(key) >= 12 {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, strings.TrimSpace(part))
	}
	return strings.TrimSpace(strings.Join(out, " ")), true
}

func splitSentences(text string) []string {
	var parts []string
	start := 0
	for i, r := range text {
		if r == '.' || r == '!' || r == '?' || r == '\n' {
			part := text[start : i+len(string(r))]
			if strings.TrimSpace(part) != "" {
				parts = append(parts, part)
			}
			start = i + len(string(r))
		}
	}
	if tail := text[start:]; strings.TrimSpace(tail) != "" {
		parts = append(parts, tail)
	}
	return parts
}

var fencedToolJSON = regexp.MustCompile("(?is)```(?:json)?\\s*(\\{\\s*\"(?:name|tool)\"\\s*:.*?\"arguments\"\\s*:.*?\\})\\s*```")

func containsPseudoCall(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "<invoke") || strings.Contains(lower, "antml:invoke") ||
		strings.Contains(lower, "<tool_call") || strings.Contains(lower, "<function_calls") ||
		strings.Contains(lower, "<function=") || strings.Contains(lower, "<function =") ||
		strings.Contains(lower, "</function>") ||
		strings.Contains(lower, "<|sqml|") || strings.Contains(lower, "</|sqml|") ||
		strings.Contains(lower, "<|dsml|") || strings.Contains(lower, "</|dsml|") ||
		fencedToolJSON.MatchString(text) ||
		llm.ContainsTextToolCall(text) || looksLikeRawBatch(text)
}

// Raw run_batch array: a degrading model sometimes emits the whole batch
// envelope's calls array as raw JSON text, e.g.
// [{"summary":"...","tool":"write","arguments":{...}}, ...], sometimes
// with the head truncated mid-object. The calls are parsed and validated,
// but never executed from salvage: mutating writes guessed from text are
// exactly what the safety line refuses. Instead the validated, deduped
// payload is handed back in a one-shot re-ask so the model reissues it as
// one structured run_batch call, which then faces the normal validation
// and permission path. The raw array is stripped from the live turn
// before first persist, cache-safe like all pseudo noise.

var rawBatchObjectStart = regexp.MustCompile(`\{\s*"(?:summary|tool|name)"\s*:`)

type rawBatch struct {
	calls []llm.StreamedToolCall
	start int // byte span of the raw array text, for stripping
	end   int
}

func looksLikeRawBatch(text string) bool {
	return rawBatchObjectStart.MatchString(text) && strings.Contains(text, `"arguments"`)
}

// parseRawBatchArray extracts complete call objects from raw JSON text.
// A truncated leading fragment (the screenshot shape: the array head cut
// mid-object) is included in the strip span but yields no call.
func parseRawBatchArray(text string) (rawBatch, bool) {
	var rb rawBatch
	locs := rawBatchObjectStart.FindAllStringIndex(text, -1)
	pos := 0
	for _, loc := range locs {
		if loc[0] < pos {
			continue // inside an object already decoded whole
		}
		dec := json.NewDecoder(strings.NewReader(text[loc[0]:]))
		var envelope struct {
			Summary   string          `json:"summary"`
			Name      string          `json:"name"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
			Args      json.RawMessage `json:"args"`
			As        string          `json:"as"`
		}
		if dec.Decode(&envelope) != nil {
			continue
		}
		name := envelope.Tool
		if name == "" {
			name = envelope.Name
		}
		args := envelope.Arguments
		if len(args) == 0 {
			args = envelope.Args
		}
		var argMap map[string]any
		if name == "" || json.Unmarshal(args, &argMap) != nil || argMap == nil {
			continue
		}
		if envelope.Summary != "" {
			if _, exists := argMap["summary"]; !exists {
				argMap["summary"] = envelope.Summary
			}
		}
		encoded, err := json.Marshal(argMap)
		if err != nil {
			continue
		}
		end := loc[0] + int(dec.InputOffset())
		if len(rb.calls) == 0 {
			rb.start = loc[0]
			// Extend over an array bracket or a truncated head fragment
			// immediately before the first complete object.
			head := strings.TrimRight(text[:loc[0]], " \t\r\n")
			if strings.HasSuffix(head, "[") || strings.HasSuffix(head, "},") || strings.HasSuffix(head, "}") {
				if idx := strings.LastIndex(head, "\n"); idx >= 0 && !strings.HasSuffix(head, "[") {
					rb.start = idx + 1
				} else if strings.HasSuffix(head, "[") {
					rb.start = len(head) - 1
				}
			}
		}
		rb.end = end
		pos = end
		rb.calls = append(rb.calls, llm.StreamedToolCall{Name: name, Arguments: string(encoded)})
	}
	if len(rb.calls) == 0 {
		return rawBatch{}, false
	}
	// A lone object with no array shape is the single-call salvage path's
	// business, not a batch. Require an array bracket or several calls.
	span := text[rb.start:rb.end]
	if len(rb.calls) < 2 && !strings.Contains(span, "[") {
		return rawBatch{}, false
	}
	// Include a trailing array bracket and separators in the strip span.
	rest := text[rb.end:]
	trimmed := strings.TrimLeft(rest, " \t\r\n,")
	if strings.HasPrefix(trimmed, "]") {
		rb.end = len(text) - len(trimmed) + 1
	}
	rb.calls = dedupeCalls(rb.calls)
	return rb, true
}

// validateRawBatch schema-validates every salvaged call. It never marks
// the batch executable: the result only feeds the structured re-ask.
func (r *Runner) validateRawBatch(rb rawBatch) (rawBatch, string) {
	for i, call := range rb.calls {
		validated, ok := r.validateSalvage(salvage{call: call, certain: true, found: true})
		if !ok {
			return rb, call.Name + " (call " + strconv.Itoa(i+1) + ")"
		}
		rb.calls[i] = validated.call
	}
	return rb, ""
}

// rawBatchReissue is the one-shot instruction forcing a clean structured
// run_batch carrying exactly the validated calls. The payload rides the
// prompt tail because the raw text was stripped before persist; without
// it the model would have lost the work it already produced.
func rawBatchReissue(rb rawBatch) string {
	type entry struct {
		Summary   string         `json:"summary"`
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
	}
	entries := make([]entry, 0, len(rb.calls))
	for _, call := range rb.calls {
		var args map[string]any
		_ = json.Unmarshal([]byte(call.Arguments), &args)
		summary, _ := args["summary"].(string)
		if summary == "" {
			summary = "Continuing the task"
		}
		delete(args, "summary")
		entries = append(entries, entry{Summary: summary, Tool: call.Name, Arguments: args})
	}
	payload, _ := json.Marshal(map[string]any{"calls": entries})
	return "Your previous tool calls arrived as malformed text and were discarded, nothing was executed. " +
		"Emit exactly one structured run_batch tool call with exactly these calls, nothing else, no prose: " +
		string(payload)
}

func stripRawBatch(text string, rb rawBatch) string {
	if rb.start < 0 || rb.end > len(text) || rb.start >= rb.end {
		return text
	}
	return strings.TrimSpace(text[:rb.start] + text[rb.end:])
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
	parseParams := func(body string) map[string]any {
		args := map[string]any{}
		for _, p := range paramPattern.FindAllStringSubmatch(body, -1) {
			args[p[1]] = parseParamValue(p[2])
		}
		for _, p := range sqmlParamPattern.FindAllStringSubmatch(body, -1) {
			// string="true" is the SQML type tag: the value stays a
			// string even when it looks like a number or boolean.
			if strings.Contains(p[2], `string="true"`) {
				args[p[1]] = strings.TrimSpace(p[3])
			} else {
				args[p[1]] = parseParamValue(p[3])
			}
		}
		return args
	}
	addParamBlock := func(name, body string) {
		args := parseParams(body)
		if len(args) == 0 {
			return
		}
		encoded, _ := json.Marshal(args)
		candidates = append(candidates, candidate{llm.StreamedToolCall{Name: name, Arguments: string(encoded)}, true})
	}
	for _, m := range invokePattern.FindAllStringSubmatch(text, -1) {
		addParamBlock(m[1], m[2])
	}
	for _, m := range functionPattern.FindAllStringSubmatch(text, -1) {
		addParamBlock(m[1], m[2])
	}
	for _, m := range sqmlInvokePattern.FindAllStringSubmatch(text, -1) {
		addParamBlock(m[1], m[2])
	}
	if len(candidates) == 0 {
		// Unclosed invoke: salvage is uncertain, so the mutating
		// safety line in validateSalvage still applies.
		for _, open := range []*regexp.Regexp{invokeOpen, sqmlInvokeOpen} {
			if m := open.FindStringSubmatch(text); m != nil {
				encoded, _ := json.Marshal(parseParams(m[2]))
				candidates = append(candidates, candidate{llm.StreamedToolCall{Name: m[1], Arguments: string(encoded)}, false})
				break
			}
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
	for _, m := range fencedToolJSON.FindAllStringSubmatch(text, -1) {
		var envelope struct {
			Name      string          `json:"name"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
			Args      json.RawMessage `json:"args"`
		}
		if json.Unmarshal([]byte(m[1]), &envelope) != nil {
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
		candidates = append(candidates, candidate{llm.StreamedToolCall{Name: name, Arguments: string(args)}, true})
	}
	unique := map[string]candidate{}
	var order []string
	for _, c := range candidates {
		fp := callFingerprint(c.call.Name, c.call.Arguments)
		if prior, ok := unique[fp]; !ok {
			unique[fp] = c
			order = append(order, fp)
		} else if c.certain && !prior.certain {
			unique[fp] = c
		}
	}
	if len(unique) == 0 {
		return salvage{}
	}
	out := salvage{found: true, certain: true}
	for _, fp := range order {
		c := unique[fp]
		out.calls = append(out.calls, c.call)
		if !c.certain {
			out.certain = false
		}
	}
	out.call = out.calls[0]
	out.ambiguous = len(out.calls) > 1
	return out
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

// streamPseudoFilter keeps pseudo-call text off live previews. Auto-heal
// strips it before persist, but content deltas reach the renderer while
// streaming, so without this the user watches the malformed blocks live
// even though history stays clean. Stateful across chunk boundaries: a
// marker split across deltas is held, never half-shown.
type streamPseudoFilter struct {
	pending  string
	closes   []string
	suppress bool // raw batch: suppress to end of stream
}

var streamMarkers = []struct {
	open   string
	closes []string
}{
	{"<function_calls>", []string{"</function_calls>"}},
	{"<antml:function_calls>", []string{"</antml:function_calls>"}},
	{"<tool_call>", []string{"</tool_call>", "</function>"}},
	{"<function=", []string{"</function>"}},
	{"<invoke", []string{"</invoke>"}},
	{"<antml:invoke", []string{"</antml:invoke>"}},
	{"<parameter", []string{"</parameter>"}},
	{"<antml:parameter", []string{"</antml:parameter>"}},
	{"<|SQML| calls", []string{"</|SQML| calls>", "</|SQML|calls>"}},
	{"<|SQML|calls", []string{"</|SQML| calls>", "</|SQML|calls>"}},
	{"<|SQML| invoke", []string{"</|SQML| invoke>", "</|SQML|invoke>"}},
	{"<|SQML|invoke", []string{"</|SQML| invoke>", "</|SQML|invoke>"}},
	{"<|SQML| parameter", []string{"</|SQML| parameter>", "</|SQML|parameter>"}},
	{"<|SQML|parameter", []string{"</|SQML| parameter>", "</|SQML|parameter>"}},
	// Stray SQML closing tag with no open in this stream: drop the
	// tag itself, keep the prose around it.
	{"</|SQML|", nil},
	{"<|DSML| calls", []string{"</|DSML| calls>", "</|DSML|calls>"}},
	{"<|DSML| invoke", []string{"</|DSML| invoke>", "</|DSML|invoke>"}},
	{"<|DSML| parameter", []string{"</|DSML| parameter>", "</|DSML|parameter>"}},
	{"</|DSML|", nil},
}

var streamRawBatch = regexp.MustCompile(`\[\s*\{\s*"(?:summary|tool|name)"\s*:`)

func (f *streamPseudoFilter) reset() { *f = streamPseudoFilter{} }

// heldSuffix returns the longest suffix of s that is a proper prefix of
// some marker or close token, so it can be held for the next chunk.
func heldSuffix(s string, tokens []string) int {
	best := 0
	for _, tok := range tokens {
		for n := 1; n < len(tok) && n <= len(s); n++ {
			if strings.HasSuffix(s, tok[:n]) && n > best {
				best = n
			}
		}
	}
	return best
}

func (f *streamPseudoFilter) feed(text string) string {
	buf := f.pending + text
	f.pending = ""
	var out strings.Builder
	for buf != "" {
		if f.suppress {
			return out.String()
		}
		if len(f.closes) > 0 {
			idx, closeLen := -1, 0
			for _, c := range f.closes {
				if i := strings.Index(buf, c); i >= 0 && (idx < 0 || i < idx) {
					idx, closeLen = i, len(c)
				}
			}
			if idx < 0 {
				hold := heldSuffix(buf, f.closes)
				f.pending = buf[len(buf)-hold:]
				return out.String()
			}
			buf = buf[idx+closeLen:]
			f.closes = nil
			continue
		}
		// Raw batch array: suppress the rest of the stream.
		if loc := streamRawBatch.FindStringIndex(buf); loc != nil {
			out.WriteString(buf[:loc[0]])
			f.suppress = true
			return out.String()
		}
		idx, marker := -1, -1
		for i, m := range streamMarkers {
			if j := strings.Index(buf, m.open); j >= 0 && (idx < 0 || j < idx) {
				idx, marker = j, i
			}
		}
		if idx < 0 {
			tokens := make([]string, len(streamMarkers))
			for i, m := range streamMarkers {
				tokens[i] = m.open
			}
			hold := heldSuffix(buf, tokens)
			out.WriteString(buf[:len(buf)-hold])
			f.pending = buf[len(buf)-hold:]
			return out.String()
		}
		out.WriteString(buf[:idx])
		rest := buf[idx:]
		end := strings.Index(rest, ">")
		if end < 0 {
			f.pending = rest
			return out.String()
		}
		f.closes = streamMarkers[marker].closes
		buf = rest[end+1:]
	}
	return out.String()
}

// finish drops anything held: a partial marker at stream end is noise,
// and the healed final text is published separately.
func (f *streamPseudoFilter) finish() string {
	f.reset()
	return ""
}
