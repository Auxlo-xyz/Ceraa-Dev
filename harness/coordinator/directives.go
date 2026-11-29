package coordinator

import (
	"fmt"
	"strings"
	"time"

	"ceraa/harness/instruction"
	"ceraa/harness/llm"
	"ceraa/harness/sessionstore"
)

// The directive ledger: the user's standing instructions, kept verbatim in
// session state and rendered deterministically on every request.
//
// Without it, a standing instruction survives folds only as the memory's
// paraphrase of it. The memory is written by the same model that just
// discarded the transcript, over MaxCheckpointChain rolls it is rewritten
// again and again, and each rewrite paraphrases a little more: an early
// "never push without a test run" decays into "tests before pushing" and
// then vanishes into the user-remarks section's "None given". The ledger is
// the deterministic answer: the exact words, recorded when they were said,
// rendered by code, never run through an LLM summarisation.
//
// What is recorded is deliberately narrow, because the ledger is built by
// rule rather than judgment:
//
//   - every mid-run steer (a prompt submitted into a live run), whatever it
//     says: a steer is by construction a correction or instruction arriving
//     mid-flight, and those are the words a fold is most likely to bury;
//   - every run-opening user turn phrased as a standing directive, using the
//     one vocabulary harness/instruction keeps (IsImperative). A directive
//     phrased as plain prose with no imperative marker and no steer is not
//     captured; the memory still carries it as it always did. This is an
//     honest boundary, not a completeness claim.
//
// A retraction or supersession is not detected and applied; it arrives as
// its own later entry, which is how the reader of the block tells them
// apart. The ledger is append-only and deduplicated by exact text, so a
// repeated instruction and a re-scanned history write once.

// maxDirectiveBlockEntries caps what the per-request block shows. The ledger
// itself is uncapped (it is session state, a few hundred bytes an entry);
// showing every entry from a months-old session is a second transcript, not
// a reminder.
const maxDirectiveBlockEntries = 8

// maxDirectiveDisplayBytes caps one entry in the block at about one dense
// sentence of policy, cut at a rune boundary. The store keeps the entry
// verbatim; this bounds only what rides every request.
const maxDirectiveDisplayBytes = 480

// recordDirective appends one entry to the session's directive ledger unless
// the exact text is already there. It reports whether anything changed.
func recordDirective(sess *sessionstore.Session, text, source string) bool {
	if sess == nil {
		return false
	}
	// The recall block the harness attaches ahead of the operator's words
	// rides inside the message; the ledger keeps the words, not the block.
	text = strings.TrimSpace(instruction.TrimRecallBlock(text))
	if text == "" {
		return false
	}
	for _, existing := range sess.Directives {
		if existing.Text == text {
			return false
		}
	}
	sess.Directives = append(sess.Directives, sessionstore.Directive{
		At:     time.Now().UTC(),
		Text:   text,
		Source: source,
	})
	return true
}

// scanTurnDirectives walks the session's user turns and records the ones
// phrased as standing directives. Synthetic turns ([system note], nudges)
// are not the user's words and are skipped. It reports how many entries were
// added, so a caller can decide whether the session needs saving.
func scanTurnDirectives(sess *sessionstore.Session) int {
	if sess == nil {
		return 0
	}
	added := 0
	for _, message := range sess.Messages {
		if message.Role != llm.RoleUser {
			continue
		}
		text := strings.TrimSpace(message.Content)
		if text == "" || instruction.IsSyntheticUserTurn(text) {
			continue
		}
		if !instruction.IsImperative(text) {
			continue
		}
		if recordDirective(sess, text, "turn") {
			added++
		}
	}
	return added
}

// directiveBlock renders the ledger for the per-request tail: the newest
// entries verbatim, newest last, with a count line when older entries exist.
// An empty ledger renders nothing.
func directiveBlock(entries []sessionstore.Directive) string {
	if len(entries) == 0 {
		return ""
	}
	// Entries stay in the order they were recorded: append order is
	// chronological order, and a directive ledger's newest word is its last.
	shown := entries
	elided := 0
	if len(entries) > maxDirectiveBlockEntries {
		shown = entries[len(entries)-maxDirectiveBlockEntries:]
		elided = len(entries) - maxDirectiveBlockEntries
	}
	var b strings.Builder
	b.WriteString("Standing user directives (the user's own words, recorded verbatim; keep following them, do not paraphrase them away):\n")
	for _, entry := range shown {
		text := entry.Text
		if len(text) > maxDirectiveDisplayBytes {
			cut := 0
			for r, ch := range text {
				if r > maxDirectiveDisplayBytes {
					break
				}
				cut = r + len(string(ch))
			}
			text = text[:cut] + "\u2026"
		}
		b.WriteString("- " + text + "\n")
	}
	if elided > 0 {
		b.WriteString(fmt.Sprintf("\u2026%d earlier directives remain in the ledger\n", elided))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// refreshDirectivesTail rebuilds the per-request directive block from the
// session's ledger, first recording any standing-directive user turns that
// have not been recorded yet. It reports whether the ledger grew, so the
// caller can persist the session.
func (r *Runner) refreshDirectivesTail(sess *sessionstore.Session) bool {
	if sess == nil {
		return false
	}
	added := scanTurnDirectives(sess)
	block := directiveBlock(sess.Directives)
	r.promptMu.Lock()
	if block == "" {
		r.directiveTail = nil
	} else {
		r.directiveTail = []llm.Item{{
			Kind: "text",
			Role: llm.RoleUser,
			Text: block,
		}}
	}
	r.promptMu.Unlock()
	return added > 0
}
