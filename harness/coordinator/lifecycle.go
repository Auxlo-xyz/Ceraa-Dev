package coordinator

import "ceraa/harness/sessionstore"

// RunOutcome and RunAction are the sessionstore attempt vocabulary, not
// copies of it. The coordinator used to re-declare both enums with
// identical values and a ClassifyRun mapping that disagreed with the
// live finish path (canceled and interrupted mapped differently) and
// had no production caller: a dead divergent copy waiting for a future
// caller to trust it.
type RunOutcome = sessionstore.AttemptOutcome

const (
	RunOutcomePending      = sessionstore.OutcomePending
	RunOutcomeSucceeded    = sessionstore.OutcomeSucceeded
	RunOutcomeFailed       = sessionstore.OutcomeFailed
	RunOutcomeInconclusive = sessionstore.OutcomeInconclusive
	RunOutcomeBlocked      = sessionstore.OutcomeBlocked
)

type RunAction = sessionstore.ActionRequired

const (
	RunActionNone   = sessionstore.ActionNone
	RunActionRetry  = sessionstore.ActionRetry
	RunActionUser   = sessionstore.ActionUser
	RunActionReview = sessionstore.ActionReview
)

// RunLifecycle is the typed terminal projection of a coordinator run.
type RunLifecycle struct {
	Status         sessionstore.RunStatus
	Outcome        RunOutcome
	ActionRequired RunAction
	Err            error
}

// ClassifyRun maps a run status to its attempt outcome and next action.
// This is the live mapping finish stamps onto attempts: cancellation is
// inconclusive with no action (the user stopped it; nothing to retry
// or review), interruption is inconclusive and retryable.
func ClassifyRun(status sessionstore.RunStatus, runErr error) RunLifecycle {
	lifecycle := RunLifecycle{Status: status, Err: runErr, ActionRequired: RunActionNone}
	switch status {
	case sessionstore.RunCompleted:
		lifecycle.Outcome = RunOutcomeSucceeded
	case sessionstore.RunFailed:
		lifecycle.Outcome = RunOutcomeFailed
		lifecycle.ActionRequired = RunActionRetry
	case sessionstore.RunInterrupted:
		lifecycle.Outcome = RunOutcomeInconclusive
		lifecycle.ActionRequired = RunActionRetry
	case sessionstore.RunCanceled:
		lifecycle.Outcome = RunOutcomeInconclusive
	default:
		lifecycle.Outcome = RunOutcomePending
	}
	return lifecycle
}
