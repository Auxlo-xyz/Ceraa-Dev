package coordinator

import (
	"fmt"
	"regexp"
	"strings"

	"ceraa/harness/sessionstore"
)

// thrashLimit is how many consecutive failures with the same error signature
// a run tolerates before the harness interrupts. Below it, retries are the
// model doing its job; at it, the model is grinding.
const thrashLimit = 3

// editRepeatNudgeLimit is where repeated edits to one file earn a warning.
// Distinct successful writes are ordinary work, so this stage never rolls
// anything back.
const editRepeatNudgeLimit = 3

// editRepeatRollbackLimit is where unverified edits to one file become a
// grind worth undoing: six edits with no passing bash check between them.
const editRepeatRollbackLimit = 6

// thrashTracker is the semantic stall detector. stallWatch catches a provider
// that stays silent; this catches a model that keeps talking and keeps failing
// the same way: one error signature repeated across steps, or one file edited
// over and over without a passing verification between edits. Neither is
// visible from inside a single step, so the harness names it on the result the
// model reads next, once per streak.
type thrashTracker struct {
	// trips counts every breaker fire this run, so evaluation can record
	// the thrash/stall trip rate rather than only run success.
	trips   int
	lastSig string
	streak  int
	// failures counts each signature across the whole run, not only
	// consecutively: alternating two errors, or a success between
	// repeats, used to reset the streak and route around the breaker.
	failures map[string]int
	// trippedAt records the failure count at the last trip per
	// signature, so the breaker re-trips every limit further failures
	// instead of firing once and then watching the same failure repeat
	// forever.
	trippedAt      map[string]int
	edits          map[string]int
	nudgedFile     map[string]bool
	rolledBackFile map[string]bool
	// rolledBackAt is the edit count at the last rollback per file;
	// another rollbackLimit unverified edits re-trips.
	rolledBackAt map[string]int
}

func newThrashTracker() *thrashTracker {
	return &thrashTracker{
		failures: map[string]int{}, trippedAt: map[string]int{},
		edits: map[string]int{}, nudgedFile: map[string]bool{},
		rolledBackFile: map[string]bool{}, rolledBackAt: map[string]int{},
	}
}

// Trips reports how many breakers fired so far this run.
func (t *thrashTracker) Trips() int { return t.trips }

// sigFor normalises a failure into a comparable signature: the tool name plus
// the first line of its error, whitespace collapsed and length-capped, so a
// shifting line number or a trailing detail does not reset the streak.
var collapseSpace = regexp.MustCompile(`\s+`)

func sigFor(tool, errText string) string {
	first := errText
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	first = collapseSpace.ReplaceAllString(strings.TrimSpace(first), " ")
	if len(first) > 160 {
		first = first[:160]
	}
	return tool + ": " + first
}

// bashCommand returns the shell command behind a call, so a failure's
// signature names what actually failed: a bash operation's bare error is
// "exit status 1", which made every unrelated non-zero exit look like the same
// grinding failure and tripped the pacing breaker on the second one.
func bashCommand(sess *sessionstore.Session, opID string) string {
	for _, op := range sess.Operations {
		if op.ID != opID {
			continue
		}
		cmd, _ := op.SpecArgs["command"].(string)
		return strings.TrimSpace(cmd)
	}
	return ""
}

// credentialRedactedNote is the warning that rides a result the credential
// filter scrubbed. Redaction is not a failure and never rolls edits back:
// the work stands, the user gets told, and the model must not retry with
// the raw value to get around the filter.
const credentialRedactedNote = "\nWarning: credentials in that result were redacted before they reached you. " +
	"Nothing was rolled back and any edits are kept as they are. " +
	"Tell the user the credentials were redacted, and do not retry with the raw credential; refer to it by its secret name instead."

// observe records one tool outcome and returns the note to attach to the
// result the model reads next, or "" when nothing is wrong. The second return
// says whether a breaker fired on THIS call: a thrash streak or six
// unverified edits to one file, which is when the runner rolls back to
// the last boundary.
func (t *thrashTracker) observe(tool, errText string, editedPaths []string, expensive bool, redacted ...bool) (string, bool) {
	credentialRedacted := len(redacted) > 0 && redacted[0]
	var notes []string
	if credentialRedacted {
		notes = append(notes, credentialRedactedNote)
	}
	tripped := false
	for _, editedPath := range editedPaths {
		t.edits[editedPath]++
		if t.edits[editedPath]-t.rolledBackAt[editedPath] >= editRepeatRollbackLimit {
			t.rolledBackAt[editedPath] = t.edits[editedPath]
			t.rolledBackFile[editedPath] = true
			t.nudgedFile[editedPath] = true
			if credentialRedacted {
				// Warn only. A credential redaction never puts edits back,
				// however many unverified edits stand behind it.
				notes = append(notes, fmt.Sprintf(editRepeatNudge, editedPath, t.edits[editedPath]))
			} else {
				notes = append(notes, fmt.Sprintf(editRepeatRollbackNudge, editedPath, t.edits[editedPath]))
				tripped = true
				t.trips++
			}
		} else if t.edits[editedPath] >= editRepeatNudgeLimit && !t.nudgedFile[editedPath] {
			t.nudgedFile[editedPath] = true
			notes = append(notes, fmt.Sprintf(editRepeatNudge, editedPath, t.edits[editedPath]))
		}
	}
	if errText == "" {
		// A success ends the consecutive streak, but the windowed
		// failure counts stand: one success between repeats of the
		// same failure is still a loop.
		t.lastSig, t.streak = "", 0
		if strings.EqualFold(tool, "bash") {
			// The edit-repeat nudge asks for a passing check between edits, so
			// a passing check is what clears the grind. Without this, three
			// early edits to a core file kept nudging for the rest of a long
			// session even after everything verified clean.
			t.edits = map[string]int{}
			t.nudgedFile = map[string]bool{}
			t.rolledBackFile = map[string]bool{}
			t.rolledBackAt = map[string]int{}
		}
		return strings.Join(notes, "\n"), tripped
	}
	if credentialRedacted {
		// A failure the credential filter touched is not grinding: the
		// redaction warning above is the whole response, no streak, no
		// rollback, edits preserved.
		return strings.Join(notes, "\n"), tripped
	}
	sig := sigFor(tool, errText)
	if sig == t.lastSig {
		t.streak++
	} else {
		t.lastSig, t.streak = sig, 1
	}
	t.failures[sig]++
	limit := thrashLimit
	if expensive {
		limit = expensiveThrashLimit
	}
	// Trip on the windowed count, and re-trip every limit further
	// failures of the same signature. The first trip rolls back; the
	// runner folds context on re-trips through the degradation score.
	if t.failures[sig]-t.trippedAt[sig] >= limit {
		t.trippedAt[sig] = t.failures[sig]
		if expensive {
			notes = append(notes, fmt.Sprintf(expensiveThrashNudge, t.failures[sig], sig))
		} else {
			notes = append(notes, fmt.Sprintf(thrashNudge, t.failures[sig], sig))
		}
		tripped = true
		t.trips++
	}
	return strings.Join(notes, "\n"), tripped
}

const thrashNudge = "That same error has now come up %d times (%s), so this approach is not working. " +
	"Try a genuinely different way, or tell the user what is blocking you instead of trying the same thing again."

const editRepeatNudge = "%s has been edited %d times without a check passing in between. " +
	"Nothing has been undone. Make sure the file actually does what you need before editing it again, or rethink the approach."

const editRepeatRollbackNudge = "%s has been edited %d times without a check passing in between, " +
	"so those edits are being put back to how the files were before. Think it through before applying anything again."

// expensiveTurnTokens is the context size at which a turn counts as expensive
// for the failure nudge: past it, every repeated failure costs
// disproportionately more than the same retry on a fresh one.
const expensiveTurnTokens = 40000

// expensiveThrashLimit is the failure streak that nudges on an expensive
// turn, one earlier than the general limit, because the same retry is far
// more costly there.
const expensiveThrashLimit = 2

// expensiveTurn reports whether the run is carrying a large context, judged
// from the last request the provider measured. With no measurement yet it is
// not expensive: the nudge exists to protect a turn already carrying context,
// not to fire on a guess.
func expensiveTurn(sess *sessionstore.Session) bool {
	for i := len(sess.Messages) - 1; i >= 0; i-- {
		if u := sess.Messages[i].Usage; u.ContextTokens() > 0 {
			return u.ContextTokens() > expensiveTurnTokens
		}
	}
	return false
}

const expensiveThrashNudge = "That same error has now come up %d times (%s), so this approach is not working. " +
	"Try a genuinely different way, or tell the user what is blocking you instead of trying the same thing again."
