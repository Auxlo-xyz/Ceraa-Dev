package telegram

import (
	"ceraa/harness/scheduler"
	"ceraa/internal/logger"
)

// isOneShotJob reports whether job fires once and never again. Only a
// run_at job qualifies: interval and cron jobs both recur, and a cron job
// has Interval == 0, so testing the interval alone deleted every cron job
// after its first firing.
func isOneShotJob(job scheduler.Job) bool {
	return job.Interval == 0 && job.Cron == "" && !job.RunAt.IsZero()
}

// runScheduledJob runs one claimed job and returns the run's real error, so
// the scheduler records it as the job's LastStatus instead of a fabricated
// success. A one-shot is removed after firing, success or failure: its next
// run is zero, so it can never fire again and would only clutter the list.
// Recurring jobs are left in place for their next claim.
func runScheduledJob(store *scheduler.Store, job scheduler.Job, run func() error) error {
	runErr := run()
	if runErr != nil {
		logger.Warn("Scheduled job " + job.Name + " failed: " + runErr.Error())
	}
	if isOneShotJob(job) {
		if removed, rerr := store.Remove(job.ID); rerr == nil && removed {
			logger.Info("Scheduled job " + job.Name + " was one-shot; removed after firing")
		}
	}
	return runErr
}
