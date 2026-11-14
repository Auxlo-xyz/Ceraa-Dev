# Scheduler to session-control seam

`harness/sessioncontrol.NewSchedulerFacade` is the narrow shared-facade mapping for scheduler control and execution.

The scheduler store remains the only owner of scheduler claims. `Store.RunWithInterval` claims a job before invoking the facade and records completion with `FinishAttempt`, using `Job.AttemptID` as the fence. The facade only maps the claimed job to the existing `LaunchFunc`; it does not start a second coordinator, create a second run registry, or complete scheduler jobs itself.

The full production launch wiring is deferred. Existing Telegram startup still owns its scheduler loop and its coordinator construction, and there is not yet one process-wide launcher that can safely be injected without changing coordinator ownership and request deduplication. Until that seam is deliberately assembled, callers may use the facade for schedule control and tests, while production execution should not be wired through a second launch path.
