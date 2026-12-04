package telegram

import (
	"strconv"
	"time"

	"ceraa/harness/sessionstore"
)

// throughput is the decode rate a set of runs achieved: output tokens over
// the wall time they took.
//
// It is the kept window's figure, because only kept runs carry timestamps: a
// pruned run's tokens survive in a session's Lifetime totals but its duration
// does not, so mixing the two would divide a lifetime token count by a
// window's seconds and report a speed nothing ran at.
type throughput struct {
	Runs    int
	Output  int
	Seconds float64
}

// Rate is tokens per second, and zero when nothing timed.
func (t throughput) Rate() float64 {
	if t.Seconds <= 0 {
		return 0
	}
	return float64(t.Output) / t.Seconds
}

// measureThroughput totals the output tokens and wall time of runs that carry
// both timestamps.
//
// Output is what the model generated, which is the figure a person means by
// t/s; a run without a duration contributes neither half, so the rate is never
// a token count divided by a guess.
func measureThroughput(runs []sessionstore.Run) throughput {
	var t throughput
	for _, run := range runs {
		if run.CreatedAt.IsZero() || run.UpdatedAt.IsZero() {
			continue
		}
		took := run.UpdatedAt.Sub(run.CreatedAt)
		if took <= 0 {
			continue
		}
		t.Runs++
		t.Output += run.Usage.OutputTokens
		t.Seconds += took.Seconds()
	}
	return t
}

// humanRate renders a throughput as tokens per second, or says why it cannot.
func humanRate(t throughput) string {
	if t.Runs == 0 {
		return "unavailable"
	}
	return strconv.FormatFloat(t.Rate(), 'f', 1, 64) + " t/s"
}

// humanSeconds renders decode time compactly: 9s, 1m30s.
func humanSeconds(seconds float64) string {
	return time.Duration(seconds * float64(time.Second)).Round(time.Second).String()
}
