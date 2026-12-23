package telegram

import (
	"errors"
	"fmt"
	"time"

	"ceraa/harness/scheduler"
	"ceraa/internal/config"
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
		// Record the final status (and its audit event) before removal:
		// removing first made the scheduler loop's completion fail with
		// job-not-found and discarded the outcome.
		_ = store.FinishAttempt(job.ID, job.AttemptID, runErr)
		if removed, rerr := store.Remove(job.ID); rerr == nil && removed {
			logger.Info("Scheduled job " + job.Name + " was one-shot; removed after firing")
		}
	}
	return runErr
}

var errScheduledJobStopped = errors.New("scheduled job stopped: creator scope no longer valid")

// validateScheduledJob rechecks a claimed job against current state and
// resolves the actor it runs as. A job never flips scope at fire time: a
// group job runs restricted (or owner-in-group) in its group, a private
// job only in the owner DM. Member jobs whose group is disabled, kicked,
// or unapproved are stopped for good; owner group jobs pause with an
// error until the group is enabled again. Legacy jobs read as owner.
func validateScheduledJob(store *scheduler.Store, job scheduler.Job) (runActor, error) {
	owner := ownerID()
	role := job.EffectiveCreatorRole()
	if job.Scope != "" && job.Scope != telegramPrivacyScope(job.ChatID) {
		stopScheduledJob(store, job)
		return runActor{}, fmt.Errorf("%w: scope %q does not match chat %d", errScheduledJobStopped, job.Scope, job.ChatID)
	}
	switch role {
	case "owner":
		if job.CreatorID != 0 && owner != 0 && job.CreatorID != owner {
			stopScheduledJob(store, job)
			return runActor{}, fmt.Errorf("%w: owner job creator mismatch", errScheduledJobStopped)
		}
	case "member":
		if job.CreatorID == 0 || (owner != 0 && job.CreatorID == owner) || job.ChatID >= 0 {
			stopScheduledJob(store, job)
			return runActor{}, fmt.Errorf("%w: member job outside a group", errScheduledJobStopped)
		}
	default:
		stopScheduledJob(store, job)
		return runActor{}, fmt.Errorf("%w: I do not know the creator role %q, so that follow-up did not run", errScheduledJobStopped, role)
	}
	if job.ChatID > 0 && owner != 0 && job.ChatID != owner {
		stopScheduledJob(store, job)
		return runActor{}, fmt.Errorf("%w: private job not addressed to the owner", errScheduledJobStopped)
	}
	if job.ChatID < 0 {
		if !defaultState.group(job.ChatID).enabled() {
			if role == "member" {
				stopScheduledJob(store, job)
				return runActor{}, fmt.Errorf("%w: group disabled or bot removed", errScheduledJobStopped)
			}
			return runActor{}, errors.New("scheduled job paused: group is not enabled")
		}
		if ok, _ := admitGroupRun(job.ChatID, time.Now()); !ok {
			return runActor{}, errors.New("scheduled job paused: group daily cap reached")
		}
	}
	if role == "member" {
		return runActor{userID: job.CreatorID, restricted: true}, nil
	}
	return runActor{userID: owner}, nil
}

func stopScheduledJob(store *scheduler.Store, job scheduler.Job) {
	if store == nil {
		return
	}
	if removed, err := store.Remove(job.ID); err == nil && removed {
		logger.Info("Scheduled job " + job.ID + " stopped: creator scope no longer valid")
	}
}

// stopMemberGroupJobs removes member-created jobs for a group the moment
// it is disabled or the bot is removed, so nothing planted survives to
// fire later. Owner group jobs stay and pause at fire time instead.
func stopMemberGroupJobs(chatID int64) {
	cfg, err := config.Load()
	if err != nil {
		return
	}
	store, err := scheduler.New(cfg.SchedulerFile)
	if err != nil {
		return
	}
	jobs, err := store.List()
	if err != nil {
		return
	}
	for _, job := range jobs {
		if job.ChatID == chatID && job.EffectiveCreatorRole() == "member" {
			stopScheduledJob(store, job)
		}
	}
}
