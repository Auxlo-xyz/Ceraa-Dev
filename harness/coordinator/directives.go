package coordinator

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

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

// recordDirectiveTurn applies one user message to the directive ledger. An
// explicit update ("follow this new directives", "start afresh", approving an
// approach earlier refused) supersedes the set in force: its own words are
// recorded first so the exact-text dedup anchors the action against a later
// rescan of history, which must not supersede directives captured after the
// update. A durable standing rule is appended. A bare rejection of the
// artifact in front of the conversation ("No, don't use that") is state, not
// policy, and records nothing: promoting it into a permanent session-wide
// standing directive made every later build re-litigate a choice the user had
// already moved past.
func recordDirectiveTurn(sess *sessionstore.Session, text, source string) (added, superseded int) {
	if instruction.IsOverrideInstruction(text) {
		if recordDirective(sess, text, "override") {
			added++
			last := len(sess.Directives) - 1
			if instruction.IsStandingDirective(text) {
				// The update carries the new rules in its own words: they
				// stay active, everything before them is retired.
				superseded += supersedeAllExcept(sess, last)
			} else {
				// A bare state transition is history, not policy: retire it
				// with the set it replaced.
				sess.Directives[last].SupersededAt = time.Now().UTC()
				superseded += supersedeActiveDirectives(sess)
			}
		}
		return added, superseded
	}
	if !instruction.IsStandingDirective(text) {
		return 0, 0
	}
	if recordDirective(sess, text, source) {
		added++
	}
	return added, superseded
}

// supersedeActiveDirectives retires every active ledger entry. It reports how
// many entries changed state.
func supersedeActiveDirectives(sess *sessionstore.Session) int {
	if sess == nil {
		return 0
	}
	superseded := 0
	now := time.Now().UTC()
	for i := range sess.Directives {
		if sess.Directives[i].SupersededAt.IsZero() {
			sess.Directives[i].SupersededAt = now
			superseded++
		}
	}
	return superseded
}

// supersedeAllExcept retires every active ledger entry except the one at
// keep, the update that carries the new rules. It reports how many entries
// changed state.
func supersedeAllExcept(sess *sessionstore.Session, keep int) int {
	if sess == nil {
		return 0
	}
	superseded := 0
	now := time.Now().UTC()
	for i := range sess.Directives {
		if i == keep {
			continue
		}
		if sess.Directives[i].SupersededAt.IsZero() {
			sess.Directives[i].SupersededAt = now
			superseded++
		}
	}
	return superseded
}

// scanTurnDirectives applies every session user turn to the directive ledger,
// in order. A run-opening turn phrased as a standing directive is recorded;
// chat is not; synthetic turns are not the user's words and are skipped. It
// reports how many entries were added and how many superseded.
func scanTurnDirectives(sess *sessionstore.Session) (added, superseded int) {
	if sess == nil {
		return 0, 0
	}
	for _, message := range sess.Messages {
		if message.Role != llm.RoleUser {
			continue
		}
		text := strings.TrimSpace(message.Content)
		if text == "" || instruction.IsSyntheticUserTurn(text) {
			continue
		}
		a, s := recordDirectiveTurn(sess, text, "turn")
		added += a
		superseded += s
	}
	return added, superseded
}

// directiveBlock renders the active ledger for the per-request tail. The block
// is framed as historical context, each entry carries its timestamp, and the
// user's newest message, an explicit override, or a new task takes precedence
// over it; superseded entries no longer ride the request. When the active
// ledger outgrows the display cap it shows the newest entries with a count of
// the rest.
func directiveBlock(entries []sessionstore.Directive) string {
	active := activeDirectives(entries)
	if len(active) == 0 {
		return ""
	}
	shown := active
	elided := 0
	if len(active) > maxDirectiveBlockEntries {
		shown = active[len(active)-maxDirectiveBlockEntries:]
		elided = len(active) - maxDirectiveBlockEntries
	}
	var b strings.Builder
	b.WriteString("Standing user directives (the user's own words, recorded verbatim; historical context: the user's newest message, an explicit override, or a new task takes precedence over these):\n")
	for _, entry := range shown {
		text := entry.Text
		if len(text) > maxDirectiveDisplayBytes {
			cut := maxDirectiveDisplayBytes
			for !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut] + "…"
		}
		stamp := ""
		if !entry.At.IsZero() {
			stamp = "[" + entry.At.UTC().Format("2006-01-02 15:04 MST") + "] "
		}
		b.WriteString("- " + stamp + text + "\n")
	}
	if elided > 0 {
		b.WriteString(fmt.Sprintf("…%d earlier directives remain in the ledger\n", elided))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// foldDirectiveGuidance is appended to the conversation after a fold. The
// stable prefix already carries the ledger, but a fold is the moment the
// model is most likely to treat the summary as the whole story; restating
// the directives verbatim at that seam keeps them in front of it until the
// next fold.
func foldDirectiveGuidance(entries []sessionstore.Directive) string {
	block := directiveBlock(entries)
	if block == "" {
		return ""
	}
	return "This conversation was just compacted into memory; the summary may have dropped details. These standing user directives still apply:\n" + block
}

// activeDirectives returns the ledger entries still in force, in recorded
// order, newest last.
func activeDirectives(entries []sessionstore.Directive) []sessionstore.Directive {
	active := make([]sessionstore.Directive, 0, len(entries))
	for _, entry := range entries {
		if entry.SupersededAt.IsZero() {
			active = append(active, entry)
		}
	}
	return active
}

// refreshDirectives rebuilds the per-request directive block from the
// session's ledger, first applying any user turn not yet applied. It reports
// whether the ledger changed, so the caller can persist the session.
func (r *Runner) refreshDirectives(sess *sessionstore.Session) bool {
	if sess == nil {
		return false
	}
	added, superseded := scanTurnDirectives(sess)
	block := directiveBlock(sess.Directives)
	r.promptMu.Lock()
	r.directiveBlock = block
	r.promptMu.Unlock()
	return added > 0 || superseded > 0
}
