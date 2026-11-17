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

// editRepeatLimit is how many edits to one file a run tolerates without a
// passing check between them.
const editRepeatLimit = 3

// thrashTracker is the semantic stall detector. stallWatch catches a provider
// that stays silent; this catches a model that keeps talking and keeps failing
// the same way: one error signature repeated across steps, or one file edited
// over and over without a passing verification between edits. Neither is
// visible from inside a single step, so the harness names it on the result the
// model reads next, once per streak.
type thrashTracker struct {
	lastSig    string
	streak     int
	nudgedSig  string
	edits      map[string]int
	nudgedFile map[string]bool
}

func newThrashTracker() *thrashTracker {
	return &thrashTracker{edits: map[string]int{}, nudgedFile: map[string]bool{}}
}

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

// observe records one tool outcome and returns the note to attach to the
// result the model reads next, or "" when nothing is wrong.
func (t *thrashTracker) observe(tool, errText, editedPath string, expensive bool) string {
	var notes []string
	if editedPath != "" {
		t.edits[editedPath]++
		if t.edits[editedPath] >= editRepeatLimit && !t.nudgedFile[editedPath] {
			t.nudgedFile[editedPath] = true
			notes = append(notes, fmt.Sprintf(editRepeatNudge, editedPath, t.edits[editedPath]))
		}
	}
	if errText == "" {
		// A success ends a failure streak: whatever comes next starts fresh.
		t.lastSig, t.streak = "", 0
		return strings.Join(notes, "\n")
	}
	sig := sigFor(tool, errText)
	if sig == t.lastSig {
		t.streak++
	} else {
		t.lastSig, t.streak = sig, 1
	}
	if t.streak >= thrashLimit && t.nudgedSig != sig {
		t.nudgedSig = sig
		notes = append(notes, fmt.Sprintf(thrashNudge, t.streak, sig))
	} else if expensive && t.streak >= expensiveThrashLimit && t.nudgedSig != sig {
		t.nudgedSig = sig
		notes = append(notes, fmt.Sprintf(expensiveThrashNudge, t.streak, sig))
	}
	return strings.Join(notes, "\n")
}

const thrashNudge = "<pacing_breaker>\n" +
	"This is failure %d in a row with the same error (%s). Stop repeating the approach: " +
	"reassess the root cause, try a materially different route, or surface the blocker " +
	"to the user in your next reply instead of iterating again.\n" +
	"</pacing_breaker>"

const editRepeatNudge = "<pacing_breaker>\n" +
	"%s has been edited %d times this run without a passing check between edits. " +
	"Verify the file actually does what you need before touching it again, or " +
	"reconsider the approach.\n" +
	"</pacing_breaker>"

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

const expensiveThrashNudge = "<pacing_breaker>\n" +
	"This is failure %d in a row with the same error (%s), and this turn is already carrying a large context. " +
	"Stop repeating the approach: reassess the root cause, try a materially different route, or surface the " +
	"blocker to the user in your next reply instead of iterating again.\n" +
	"</pacing_breaker>"
