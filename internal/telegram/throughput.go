package telegram

import (
	"strconv"
	"time"

	"ceraa/harness/sessionstore"
)

// throughput is the decode rate a set of runs achieved: generated tokens
// (output plus reasoning) over the time the provider spent streaming them.
//
// The math matches OpenCode's session t/s: each request counts from its first
// streamed token to the end of the response body, so time to first token, tool
// calls and queueing are not divided into the rate, and tokens and durations
// are summed before dividing so a long request weighs more than a short one.
//
// It is the kept window's figure, because only kept runs carry their
// per-request breakdown: a pruned run's tokens survive in a session's Lifetime
// totals but its streaming time does not, so mixing the two would divide a
// lifetime token count by a window's seconds and report a speed nothing ran at.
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

// measureThroughput totals the generated tokens and streaming time of runs
// whose every request carries both ends of its decode window.
//
// A run is all-or-nothing: one untimed request would divide real tokens by a
// fraction of the time they took, so the run contributes neither half. That is
// also why runs recorded before the window was captured are simply absent from
// the rate rather than folded in at their wall time.
func measureThroughput(runs []sessionstore.Run) throughput {
	var t throughput
	for _, run := range runs {
		output, seconds, timed := runDecode(run)
		if !timed {
			continue
		}
		t.Runs++
		t.Output += output
		t.Seconds += seconds
	}
	return t
}

// runDecode is one run's decode window: generated tokens over the time the
// provider spent streaming them, or not timed when any request lacks a trusted
// token count or a positive window.
func runDecode(run sessionstore.Run) (output int, seconds float64, timed bool) {
	if len(run.RequestBreakdown) == 0 {
		return 0, 0, false
	}
	for _, req := range run.RequestBreakdown {
		if req.FirstTokenAt.IsZero() || req.StreamedAt.IsZero() {
			return 0, 0, false
		}
		took := req.StreamedAt.Sub(req.FirstTokenAt)
		if took <= 0 {
			return 0, 0, false
		}
		output += req.OutputTokens + req.ReasoningTokens
		seconds += took.Seconds()
	}
	return output, seconds, true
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
