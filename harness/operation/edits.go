package operation

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Locating old_text, and turning a failed match into something the caller can act
// on without reading the file.
//
// The tools replace by exact text because a shell edit succeeds whether or not the
// file said what the model assumed, so a stale read becomes a silent corruption.
// That safety is the reason the interface is what it is, and it is kept here: the
// text must still be present, and exactly one occurrence is replaced.
//
// What was missing was a way back from a failed match. "found 3 occurrences" is
// not actionable, because it says how many and not where, so the only route to a
// fix was a read round trip or a guess at more context. Everything here exists to
// close that: the line of every occurrence, a way to name which one, and a hint
// when the text is present but differs only in whitespace.

// editMatch is where old_text was found in a file.
type editMatch struct {
	// count is how many times old_text occurs.
	count int
	// offsets are the byte offsets of those occurrences, in order.
	offsets []int
}

// locate finds every occurrence of oldText in content.
func locate(content, oldText string) editMatch {
	match := editMatch{}
	if oldText == "" {
		return match
	}
	for from := 0; ; {
		at := strings.Index(content[from:], oldText)
		if at < 0 {
			break
		}
		match.offsets = append(match.offsets, from+at)
		from += at + len(oldText)
	}
	match.count = len(match.offsets)
	return match
}

// lineAt is the 1-based line number of a byte offset.
//
// Counted rather than indexed, because there are at most a handful of offsets and
// a line-start table would be more code than the answer is worth.
func lineAt(content string, offset int) int {
	if offset > len(content) {
		offset = len(content)
	}
	return 1 + strings.Count(content[:offset], "\n")
}

// lineList renders every occurrence's line, so a caller picking one does not have
// to read the file to find out which is which.
func (m editMatch) lineList(content string) string {
	lines := make([]string, 0, len(m.offsets))
	for _, offset := range m.offsets {
		lines = append(lines, fmt.Sprintf("%d", lineAt(content, offset)))
	}
	return strings.Join(lines, ", ")
}

// closestMatches reports the file regions nearest oldText, so a failed edit
// names what is actually there instead of sending the model to read the file
// to find out. Similarity is a character-bigram Dice score over
// whitespace-collapsed text: cheap enough to run on every miss and stable
// under the indentation and trailing-space shifts that usually cause one.
// Whole regions are compared, not only single lines, because the misses that
// cost a turn are multi-line blocks shifted by one changed word. The scan is
// capped so a pathological file cannot turn one failed edit into an
// unbounded one.
func closestMatches(content, oldText string, max int) string {
	needle := strings.Join(strings.Fields(oldText), " ")
	if len(needle) > 200 {
		needle = needle[:200]
	}
	if len(needle) < 4 {
		return ""
	}
	needleGrams := bigramSet(needle)
	if len(needleGrams) == 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 20000 {
		lines = lines[:20000]
	}
	type candidate struct {
		label   string
		snippet string
		score   float64
	}
	best := make([]candidate, 0, max)
	insert := func(label, raw string, score float64) {
		if score < 0.15 {
			return
		}
		// best is sorted by score, highest first. A candidate that does not
		// beat the worst one kept is dropped, not inserted: the first version
		// of this loop walked a full list down to the front on any passing
		// score and evicted the best entries with the worst.
		pos := 0
		for pos < len(best) && best[pos].score >= score {
			pos++
		}
		if pos == max {
			return
		}
		c := candidate{label: label, snippet: trimSnippet(raw, 100), score: score}
		best = append(best, candidate{})
		copy(best[pos+1:], best[pos:])
		best[pos] = c
		if len(best) > max {
			best = best[:max]
		}
	}
	for i, raw := range lines {
		if hay := strings.Join(strings.Fields(raw), " "); hay != "" {
			insert(fmt.Sprintf("line %d", i+1), raw, diceScore(needleGrams, bigramSet(hay)))
		}
		if i+2 < len(lines) {
			window := strings.Join(strings.Fields(raw+" "+lines[i+1]+" "+lines[i+2]), " ")
			if window != "" {
				insert(fmt.Sprintf("lines %d-%d", i+1, i+3), raw, diceScore(needleGrams, bigramSet(window)))
			}
		}
	}
	if len(best) == 0 {
		return ""
	}
	parts := make([]string, 0, len(best))
	for _, c := range best {
		parts = append(parts, fmt.Sprintf("%s: %s", c.label, c.snippet))
	}
	return strings.Join(parts, "; ")
}

// bigramSet returns the set of byte bigrams in s. An empty set means the text
// is too short to compare usefully.
func bigramSet(s string) map[string]struct{} {
	grams := make(map[string]struct{}, len(s))
	for i := 0; i+1 < len(s); i++ {
		grams[s[i:i+2]] = struct{}{}
	}
	return grams
}

// diceScore is the Dice coefficient between two bigram sets: twice the shared
// bigrams over the total, in 0..1.
func diceScore(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	shared := 0
	for g := range a {
		if _, ok := b[g]; ok {
			shared++
		}
	}
	return 2 * float64(shared) / float64(len(a)+len(b))
}

// trimSnippet shortens a reported line so a hint stays a hint.
func trimSnippet(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// occurrenceArg is the 1-based occurrence the caller asked for. Zero means none
// was asked for, which is the original contract: exactly one match, no choice.
func occurrenceArg(args map[string]any) int {
	switch typed := args["occurrence"].(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	default:
		return 0
	}
}

// resolve picks the byte offset to replace, or explains why it cannot.
//
// Two rules, and the second is the one that keeps the safety property intact:
// without an explicit occurrence the text must be unique, exactly as before, and
// with one it must still be present and the requested one must exist. Nothing here
// can report success for a replacement that did not happen.
func (m editMatch) resolve(content, file, oldText string, occurrence int) (int, string) {
	switch {
	case m.count == 0:
		hint := whitespaceHint(content, oldText)
		closest := closestMatches(content, oldText, 2)
		if hint > 0 {
			if closest != "" {
				return 0, fmt.Sprintf("the exact text in old_text was not found in %s; it differs only in whitespace from line %d, so check the indentation or the trailing space. Closest lines: %s", file, hint, closest)
			}
			return 0, fmt.Sprintf("the exact text in old_text was not found in %s; it differs only in whitespace from line %d, so check the indentation or the trailing space", file, hint)
		}
		if closest != "" {
			return 0, fmt.Sprintf("the exact text in old_text was not found in %s. Closest lines: %s", file, closest)
		}
		return 0, fmt.Sprintf("the exact text in old_text was not found in %s", file)
	case occurrence == 0:
		if m.count == 1 {
			return m.offsets[0], ""
		}
		return 0, fmt.Sprintf(
			"the exact text in old_text appears %d times in %s, at lines %s; add more surrounding text to make it unique, or set occurrence to choose one",
			m.count, file, m.lineList(content))
	case occurrence < 1:
		return 0, fmt.Sprintf("occurrence is %d; counting starts at 1", occurrence)
	case occurrence > m.count:
		return 0, fmt.Sprintf("occurrence %d does not exist: the exact text in old_text appears %d times in %s, at lines %s",
			occurrence, m.count, file, m.lineList(content))
	default:
		return m.offsets[occurrence-1], ""
	}
}

// whitespaceHint reports the 1-based line where oldText appears once whitespace
// runs are collapsed and ends are trimmed, or 0 when it does not.
//
// A fact about the file rather than a guess about intent. Trailing whitespace, a
// tab written for spaces, or a missing final newline produce a count of zero and
// an error that tells the model nothing, which is the most common way this fails
// and the easiest to fix once named.
func whitespaceHint(content, oldText string) int {
	want := normaliseWhitespace(oldText)
	if want == "" {
		return 0
	}
	lines := strings.Split(content, "\n")
	wantLines := strings.Split(want, "\n")
	if len(wantLines) > len(lines) {
		return 0
	}
	for i := 0; i+len(wantLines) <= len(lines); i++ {
		if strings.Join(normaliseLines(lines[i:i+len(wantLines)]), "\n") == want {
			return i + 1
		}
	}
	return 0
}

func normaliseWhitespace(value string) string {
	return strings.Join(normaliseLines(strings.Split(value, "\n")), "\n")
}

func normaliseLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, strings.Join(strings.Fields(line), " "))
	}
	return out
}

// editOutcome is what one edit in a batch did: the 1-based line it landed on,
// how many occurrences it replaced or lines it removed, or why it failed.
type editOutcome struct {
	index   int
	line    int
	count   int
	removed int
	reason  string
}

// applyEdits applies a batch in order, each edit against the content the one
// before it produced.
//
// Sequential is the semantics the caller expects: a later edit may touch text
// an earlier one introduced, and an occurrence count reflects the file as it is
// when that edit runs. Every failure is still collected and reported at once,
// and the returned content is only meaningful when ok is true.
func applyEdits(content, file string, edits []map[string]any) (string, []editOutcome, bool) {
	outcomes := make([]editOutcome, 0, len(edits))
	updated := content
	failed := false
	for i, pair := range edits {
		next, outcome := applyOneEdit(updated, file, i, pair)
		if outcome.reason != "" {
			failed = true
		} else {
			updated = next
		}
		outcomes = append(outcomes, outcome)
	}
	if failed {
		return "", outcomes, false
	}
	return updated, outcomes, true
}

// applyOneEdit applies one edit record: a range between two anchors, a
// replace-all, or one exact replacement.
func applyOneEdit(content, file string, index int, pair map[string]any) (string, editOutcome) {
	out := editOutcome{index: index}
	newText, _ := pair["new_text"].(string)
	if start, _ := pair["start"].(string); start != "" {
		end, _ := pair["end"].(string)
		if end == "" {
			out.reason = "give both start and end for that edit"
			return content, out
		}
		match := locate(content, start)
		occ := occurrenceArg(pair)
		if occ == 0 {
			occ = 1
		}
		switch {
		case match.count == 0:
			out.reason = fmt.Sprintf("the start text was not found in %s", file)
			return content, out
		case occ > match.count:
			out.reason = fmt.Sprintf("the start text appears %d times in %s, at lines %s; occurrence %d does not exist", match.count, file, match.lineList(content), occ)
			return content, out
		}
		from := match.offsets[occ-1]
		endRel := strings.Index(content[from+len(start):], end)
		if endRel < 0 {
			out.reason = fmt.Sprintf("the end text was not found after the start text in %s", file)
			return content, out
		}
		to := from + len(start) + endRel + len(end)
		out.line = lineAt(content, from)
		out.removed = strings.Count(content[from:to], "\n")
		return content[:from] + newText + content[to:], out
	}
	oldText, _ := pair["old_text"].(string)
	if oldText == "" {
		out.reason = "that edit needs old_text, or both start and end"
		return content, out
	}
	match := locate(content, oldText)
	if replaceAllArg(pair) {
		if match.count == 0 {
			out.reason = fmt.Sprintf("the exact text in old_text was not found in %s", file)
			return content, out
		}
		out.line = lineAt(content, match.offsets[0])
		out.count = match.count
		return strings.ReplaceAll(content, oldText, newText), out
	}
	offset, reason := match.resolve(content, file, oldText, occurrenceArg(pair))
	if reason != "" {
		out.reason = reason
		return content, out
	}
	out.line = lineAt(content, offset)
	return content[:offset] + newText + content[offset+len(oldText):], out
}

// replaceAllArg reports an explicit replace_all request.
func replaceAllArg(args map[string]any) bool {
	all, _ := args["replace_all"].(bool)
	return all
}

// renderEditOutcomes renders one line per edit, for the dry-run report and the
// applied summary.
func renderEditOutcomes(outcomes []editOutcome) string {
	lines := make([]string, 0, len(outcomes))
	for _, o := range outcomes {
		if o.reason != "" {
			lines = append(lines, fmt.Sprintf("edit %d: %s", o.index+1, o.reason))
			continue
		}
		note := ""
		if o.count > 1 {
			note = fmt.Sprintf(" (%d places)", o.count)
		}
		if o.removed > 0 {
			note += fmt.Sprintf(" (%d lines removed)", o.removed)
		}
		lines = append(lines, fmt.Sprintf("edit %d: line %d%s", o.index+1, o.line, note))
	}
	return strings.Join(lines, "\n  ")
}

// batchFailureText renders every failure in one message, so one reply is enough
// to fix all of them.
//
// total is the size of the batch, not the size of the failure list, so the model
// can tell "one of these five is wrong" from "this one is wrong" and keep going
// on the four that were fine.
func batchFailureText(file string, total int, failures []editOutcome) string {
	parts := make([]string, 0, len(failures))
	for _, failure := range failures {
		// Outcomes are returned for every edit, so the successes are skipped:
		// only a failure belongs in a failure message.
		if failure.reason == "" {
			continue
		}
		// One-based, to match the occurrence argument the schema and the prompt
		// both describe as 1-based. Reporting a zero-based index next to a
		// 1-based parameter is how a model retries the wrong edit.
		parts = append(parts, fmt.Sprintf("edit %d: %s", failure.index+1, failure.reason))
	}
	failed := len(parts)
	// The noun agrees with the failure count, and the batch size is always the
	// plural one. "1 of 2 edit did not match" is what a single shared noun
	// produces, and it reads as a bug in the tool.
	if failed == 1 && total == 1 {
		return fmt.Sprintf("the edit in %s did not match; nothing was written:\n  %s",
			file, strings.Join(parts, "\n  "))
	}
	return fmt.Sprintf("%d of the %d edits in %s did not match; nothing was written:\n  %s",
		failed, total, file, strings.Join(parts, "\n  "))
}

// editFileLabel is the name used in a message. The basename, because a full path
// in an error is noise the model has to read past to find the useful part.
func editFileLabel(path string) string {
	if base := filepath.Base(path); base != "" {
		return base
	}
	return path
}
