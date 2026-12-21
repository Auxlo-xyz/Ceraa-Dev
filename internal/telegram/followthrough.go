package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ceraa/harness/followthrough"
	"ceraa/harness/netguard"
	"ceraa/harness/scheduler"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/envs"
	"ceraa/internal/health"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
)

// Telegram wiring for the follow-through loop. The package owns state,
// timing, dedupe, caps, and scope; this file owns the store singleton, the
// one-minute watcher goroutine, the probes over existing Ceraa state,
// owner-private delivery with decision buttons, and the ft: callback that
// answers a decision and wakes the session with a bounded instruction.
//
// Delivery is owner-private only. A group or member-created item can never
// notify the owner (followthrough.CanNotifyOwner), and this wiring never
// delivers anywhere else, so such an item's notification is suppressed
// rather than rerouted. CERAA_PROACTIVITY=off disables the whole surface:
// no store, no watcher tick, no delivery, and a tap on an old button
// answers with that fact instead of executing.

// followThroughStoreMu guards the singleton. The store itself reloads under
// a file lock on every operation, so one instance is safe to share between
// the watcher, callbacks, and the Mini App.
var (
	followThroughStoreMu   sync.Mutex
	followThroughSingleton *followthrough.Store
	followThroughStorePath string
)

// followThroughEnabled reports whether proactive follow-through is on.
// Only an explicit off value disables it; unset means on.
func followThroughEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Get("PROACTIVITY"))) {
	case "off", "false", "0", "no":
		return false
	}
	return true
}

// followThroughPath resolves the registry file: CERAA_FOLLOWTHROUGH_FILE
// when set, else followthrough.json in the data directory.
func followThroughPath() string {
	if override := strings.TrimSpace(envs.Get("FOLLOWTHROUGH_FILE")); override != "" {
		return override
	}
	return filepath.Join(paths.DataDir(), "followthrough.json")
}

// FollowThroughStore returns the shared follow-through registry, or nil
// when CERAA_PROACTIVITY=off. Mini App wiring should nil-check it. The
// singleton is rebuilt if the resolved path changes, so an env change (or
// a test pointing at a scratch file) never serves a stale registry.
func FollowThroughStore() *followthrough.Store {
	if !followThroughEnabled() {
		return nil
	}
	path := followThroughPath()
	followThroughStoreMu.Lock()
	defer followThroughStoreMu.Unlock()
	if followThroughSingleton == nil || followThroughStorePath != path {
		followThroughSingleton = followthrough.NewStore(path, followthrough.DefaultPolicy())
		followThroughStorePath = path
	}
	return followThroughSingleton
}

// startFollowThroughWatcher launches the watcher loop for the daemon's
// lifetime, beside the health monitor. The goroutine starts even when
// proactivity is off at boot and re-checks every cycle, so flipping
// CERAA_PROACTIVITY on applies without a restart; while off, every cycle
// is a no-op. The first enabled cycle reconciles subagent preparation
// lost to the restart (no child survives a restart, so liveChild is
// always false here) and the same cycle's tick delivers the loss
// notifications the reconcile pended.
func startFollowThroughWatcher(ctx context.Context, token string, allowID int64) {
	if allowID <= 0 {
		return
	}
	go func() {
		reconciled := false
		for {
			if followThroughEnabled() {
				if !reconciled {
					reconciled = followThroughReconcile(token, allowID, time.Now())
				}
				followThroughTickOnce(ctx, token, allowID, time.Now())
			}
			timer := time.NewTimer(time.Minute)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// followThroughReconcile runs boot recovery once. Loss outcomes pend a
// notification on the item so the watcher tick that follows delivers
// them through the normal quiet-hours, cap, and cooldown policy, with
// decision buttons attached for a lost-preparation decision. An expired
// item is the one exception: the tick only flushes open items, so its
// expiry note is claimed and delivered here, and only when the owner was
// told about the item in the first place. It reports whether reconcile
// completed; a failure retries next cycle, which is safe because every
// outcome it already recorded is durable and will not repeat.
func followThroughReconcile(token string, allowID int64, now time.Time) bool {
	store := FollowThroughStore()
	if store == nil {
		return false
	}
	results, err := store.Reconcile(now, func(string) bool { return false })
	for _, result := range results {
		logger.Info("follow-through reconcile: " + result.Action + " " + result.ItemID + ": " + result.Loss)
		switch result.Action {
		case "decision_created":
			summary := result.Loss
			if decision, derr := store.GetDecision(result.DecisionID); derr == nil && decision.Question != "" {
				summary += " " + decision.Question
			}
			pendFollowThroughNotification(store, result.ItemID, followthrough.NotifyDecision,
				followthrough.Fingerprint(result.ItemID, "recovery-decision", result.DecisionID), summary)
		case "retry_scheduled":
			pendFollowThroughNotification(store, result.ItemID, followthrough.NotifyFailedWork,
				followthrough.Fingerprint(result.ItemID, "recovery-retry", result.Loss),
				result.Loss+". Retry is scheduled.")
		case "decision_expired":
			pendFollowThroughNotification(store, result.ItemID, followthrough.NotifyExpiry,
				followthrough.Fingerprint(result.ItemID, "decision-expired", result.DecisionID), result.Loss)
		case "item_expired":
			item, ierr := store.GetItem(result.ItemID)
			if ierr != nil || !item.Announced {
				continue
			}
			fingerprint := followthrough.Fingerprint(result.ItemID, "item-expired", item.LastFingerprint)
			verdict, claimed, cerr := store.ClaimNotification(result.ItemID, followthrough.NotifyExpiry, fingerprint, result.Loss, false, now)
			if cerr != nil {
				logger.Warn("follow-through expiry claim failed: " + cerr.Error())
				continue
			}
			if verdict.Send {
				deliverFollowThroughNotification(token, allowID, store, followthrough.Notification{
					ItemID:      claimed.ID,
					Fingerprint: fingerprint,
					Kind:        followthrough.NotifyExpiry,
					Scope:       followthrough.NormalizeScope(claimed.OwnerScope),
					SessionID:   claimed.SessionID,
					ChatID:      claimed.ChatID,
					Title:       claimed.Title,
					Summary:     result.Loss,
					Text:        claimed.Title + ": " + result.Loss + ".",
				}, now)
			}
		}
	}
	if err != nil {
		logger.Warn("follow-through reconcile failed: " + err.Error())
		return false
	}
	return true
}

// pendFollowThroughNotification records a notification for the next tick
// flush. It replaces any older pending note: the loss is the newer and
// more important fact, and for a decision it is the only path that
// attaches the buttons.
func pendFollowThroughNotification(store *followthrough.Store, itemID string, kind followthrough.NotifyKind, fingerprint, summary string) {
	if _, err := store.UpdateItem(itemID, "watcher", func(item *followthrough.Item) error {
		item.PendingNotification = true
		item.PendingFingerprint = fingerprint
		item.PendingKind = string(kind)
		item.PendingSummary = summary
		return nil
	}); err != nil {
		logger.Warn("follow-through pend notification failed: " + err.Error())
	}
}

// followThroughTickOnce is one watcher cycle: probe what is due, deliver
// what the tick claimed, confirm or fail each delivery. A panic in a
// probe must not take the daemon down with it.
func followThroughTickOnce(ctx context.Context, token string, allowID int64, now time.Time) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.Warn(fmt.Sprintf("follow-through tick panicked: %v", recovered))
		}
	}()
	store := FollowThroughStore()
	if store == nil {
		return
	}
	result, err := newFollowThroughWatcher(store).Tick(ctx, now)
	if err != nil {
		logger.Warn("follow-through tick failed: " + err.Error())
		return
	}
	for _, tickErr := range result.Errors {
		logger.Warn("follow-through probe " + tickErr.ItemID + ": " + tickErr.Err.Error())
	}
	for _, notification := range result.Notifications {
		deliverFollowThroughNotification(token, allowID, store, notification, now)
	}
	for _, candidate := range result.PreparationCandidates {
		startFollowThroughPreparation(token, allowID, store, candidate, now)
	}
}

// startFollowThroughPreparation runs one bounded prepare-only pass for a
// candidate the watcher surfaced. Authority is stated in the prompt and
// bounded by the item: prepare the next safe step, never publish, spend,
// delete, message third parties, or bypass a stated preference. The run
// goes through the normal owner prompt path in the item's session, so
// permissions, scope, and tool restrictions are the session's own.
func startFollowThroughPreparation(token string, allowID int64, store *followthrough.Store, item followthrough.Item, now time.Time) {
	if !followthrough.CanNotifyOwner(item) || item.SessionID == "" {
		return
	}
	attemptID := followthrough.Fingerprint(item.ID, "prep", now.Format(time.RFC3339Nano))[:16]
	if _, err := store.BeginPreparation(item.ID, item.SessionID, attemptID); err != nil {
		logger.Warn("follow-through preparation begin failed: " + err.Error())
		return
	}
	prompt := "Proactive follow-through preparation. Commitment: " + item.Title +
		". Objective: " + item.Objective + ". Blocker: " + item.BlockerSummary +
		". Prepare only: " + item.PrepareHint +
		". Do not publish, post, submit, spend, delete, deploy, push, or message anyone. " +
		"Do not bypass any stated preference. Leave the prepared work where it can be reviewed and report briefly what is ready and what decision, if any, is needed."
	go func() {
		err := handlePromptInAs(token, allowID, prompt, 0, item.SessionID, "", runActor{userID: allowID})
		outcome := followthrough.StateReady
		summary := "Preparation ready for review."
		if err != nil {
			outcome = followthrough.StateBlocked
			summary = "Preparation run failed: " + err.Error()
		}
		if _, cerr := store.CompletePreparation(item.ID, attemptID, outcome, nil, summary); cerr != nil {
			logger.Warn("follow-through preparation complete failed: " + cerr.Error())
		}
	}()
}

// newFollowThroughWatcher builds the watcher over existing Ceraa state.
// Every probe is read-only. Command watches run only the allowlisted
// templates: "which" and its "command-exists" alias, both a plain
// command lookup whose arguments can only name commands to look up.
func newFollowThroughWatcher(store *followthrough.Store) *followthrough.Watcher {
	schedulerFile := filepath.Join(paths.DataDir(), "scheduler.json")
	fileRoots := []string{paths.DataDir(), paths.FilesDir()}
	if cfg, err := config.Load(); err == nil {
		if cfg.SchedulerFile != "" {
			schedulerFile = cfg.SchedulerFile
		}
		if root := cfg.WorkspaceRootPath(); root != "" {
			fileRoots = append([]string{root}, fileRoots...)
		}
	}
	return &followthrough.Watcher{
		Store: store,
		Probes: followthrough.Probes{
			HTTP: followThroughHTTPProbe,
			Job: func(jobID string) (followthrough.StateProbe, error) {
				return followThroughJobProbe(schedulerFile, jobID)
			},
			Task:   followThroughTaskProbe,
			Health: followThroughHealthProbe,
			Manual: followThroughManualProbe,
		},
		CommandTemplates: map[string][]string{
			"which":          {"which"},
			"command-exists": {"which"},
		},
		FileRoots: fileRoots,
	}
}

// followThroughJobProbe reads scheduler state from the scheduler file
// without joining the scheduler: ListFile is the lock-free observer read
// the health monitor already uses. The summary carries state only, never
// the job prompt or its error text.
func followThroughJobProbe(schedulerFile, jobID string) (followthrough.StateProbe, error) {
	jobs, err := scheduler.ListFile(schedulerFile)
	if err != nil {
		return followthrough.StateProbe{}, err
	}
	for _, job := range jobs {
		if job.ID != jobID {
			continue
		}
		probe := followthrough.StateProbe{State: string(job.LastStatus)}
		switch job.LastStatus {
		case scheduler.StatusSuccess:
			probe.Done = true
			probe.Cleared = true
			probe.Summary = "Scheduled job finished successfully."
		case scheduler.StatusError:
			probe.Failed = true
			probe.Summary = "Scheduled job last run failed."
		case scheduler.StatusRunning:
			probe.Summary = "Scheduled job is running."
		default:
			probe.State = "waiting"
			probe.Summary = "Scheduled job is waiting for its next run."
		}
		return probe, nil
	}
	return followthrough.StateProbe{
		State:   "missing",
		Failed:  true,
		Summary: "Scheduled job no longer exists.",
	}, nil
}

// followThroughTaskProbe reads a subagent child's recorded outcome from
// the session store. A child with no TaskState is still running or was
// lost with the process; boot reconcile, not this probe, tells those
// apart, so the probe reports it as unreported rather than failed.
func followThroughTaskProbe(taskID string) (followthrough.StateProbe, error) {
	store, err := configuredStore()
	if err != nil {
		return followthrough.StateProbe{}, err
	}
	child, err := store.Load(taskID)
	if err != nil {
		return followthrough.StateProbe{}, err
	}
	switch child.TaskState {
	case sessionstore.TaskCompleted:
		return followthrough.StateProbe{State: "completed", Done: true, Cleared: true, Summary: "Background task completed."}, nil
	case sessionstore.TaskFailed, sessionstore.TaskStopped, sessionstore.TaskInterrupted:
		return followthrough.StateProbe{State: string(child.TaskState), Failed: true, Summary: "Background task " + string(child.TaskState) + "."}, nil
	case "":
		return followthrough.StateProbe{State: "unreported", Summary: "Background task has not reported yet."}, nil
	default:
		return followthrough.StateProbe{State: string(child.TaskState), Summary: "Background task state is " + string(child.TaskState) + "."}, nil
	}
}

// followThroughHealthProbe reads the health monitor's persisted verdict,
// the existing state, instead of collecting a fresh report per probe.
// Only the overall verdict is available that way; a named check target
// is a wiring gap and errors, which the watcher records silently.
func followThroughHealthProbe(target string) (followthrough.StateProbe, error) {
	if target != "" && target != "overall" {
		return followthrough.StateProbe{}, fmt.Errorf("health probe target %q is not supported", target)
	}
	status := health.LoadAlertState(health.StatePath()).LastStatus
	switch status {
	case health.StatusHealthy:
		return followthrough.StateProbe{State: string(status), Cleared: true, Done: true, Summary: "Health is back to healthy."}, nil
	case health.StatusUnhealthy:
		return followthrough.StateProbe{State: string(status), Failed: true, Summary: "Health is unhealthy."}, nil
	case "":
		return followthrough.StateProbe{State: "unknown", Summary: "No health report has been collected yet."}, nil
	default:
		return followthrough.StateProbe{State: string(status), Summary: "Health is " + string(status) + "."}, nil
	}
}

// followThroughHTTPProbe checks a URL through netguard, both the
// pre-flight CheckURL and the guarded dialer, and hashes a bounded body
// read. The summary carries the status only, never the URL.
func followThroughHTTPProbe(ctx context.Context, target string) (followthrough.HTTPProbe, error) {
	if err := netguard.CheckURL(ctx, target); err != nil {
		return followthrough.HTTPProbe{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return followthrough.HTTPProbe{}, err
	}
	req.Header.Set("User-Agent", "Ceraa follow-through watcher")
	resp, err := netguard.Client(15 * time.Second).Do(req)
	if err != nil {
		// No answer is evidence with a stable fingerprint, not a probe
		// failure: when the service comes back, the change is what
		// notifies. The error text can carry the URL, so it stays out.
		return followthrough.HTTPProbe{StatusCode: 0, Summary: "Service did not answer."}, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	sum := sha256.Sum256(body)
	return followthrough.HTTPProbe{
		StatusCode: resp.StatusCode,
		BodyHash:   hex.EncodeToString(sum[:]),
		Summary:    fmt.Sprintf("Service answered with status %d.", resp.StatusCode),
	}, nil
}

// followThroughManualProbe treats a goal or manual item's watch target
// as a command name and checks it with exec.LookPath, which executes
// nothing. That is the blocked-on-a-missing-tool shape: the item clears
// when the command appears. A target that is not a plain command name
// keeps the watcher's stable, silent manual fingerprint.
func followThroughManualProbe(item followthrough.Item) (followthrough.ProbeResult, error) {
	name := strings.TrimSpace(item.WatchTarget)
	switch item.SourceKind {
	case followthrough.SourceGoal, followthrough.SourceManual, "":
	default:
		name = ""
	}
	if !isCommandName(name) {
		return followthrough.ProbeResult{
			Fingerprint: followthrough.Fingerprint("manual", item.ID, string(item.State), item.BlockerSummary),
			Summary:     item.BlockerSummary,
		}, nil
	}
	if _, err := exec.LookPath(name); err == nil {
		return followthrough.ProbeResult{
			Fingerprint: followthrough.Fingerprint("manual-command", name, "available"),
			Summary:     "Command " + name + " is available.",
			Cleared:     true,
			Ready:       true,
		}, nil
	}
	return followthrough.ProbeResult{
		Fingerprint: followthrough.Fingerprint("manual-command", name, "missing"),
		Summary:     "Command " + name + " is not available yet.",
	}, nil
}

// isCommandName reports whether a watch target is a plain command name:
// no path, no arguments, nothing a shell would interpret.
func isCommandName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-' || r == '+':
		default:
			return false
		}
	}
	return true
}

// deliverFollowThroughNotification sends one claimed notification to the
// owner's private chat and confirms or fails the claim. Anything that
// may not notify the owner is suppressed: the claim is released and the
// pending note cleared, so it neither reroutes nor retries every tick.
func deliverFollowThroughNotification(token string, allowID int64, store *followthrough.Store, notification followthrough.Notification, now time.Time) {
	item, err := store.GetItem(notification.ItemID)
	if err != nil || followthrough.NormalizeScope(notification.Scope) != followthrough.ScopeOwner || !followthrough.CanNotifyOwner(item) {
		logger.Warn("follow-through notification suppressed for non-owner item " + notification.ItemID)
		suppressFollowThroughNotification(store, notification, now)
		return
	}
	if allowID <= 0 {
		_ = store.FailNotification(notification.ItemID, notification.Fingerprint, notification.Summary, now)
		return
	}
	text, keyboard := followThroughNotificationMessage(store, notification)
	if sendWithKeyboard(token, allowID, text, keyboard) == 0 {
		if err := store.FailNotification(notification.ItemID, notification.Fingerprint, notification.Summary, now); err != nil {
			logger.Warn("follow-through fail notification: " + err.Error())
		}
		return
	}
	if err := store.ConfirmNotification(notification.ItemID, notification.Fingerprint, now); err != nil {
		logger.Warn("follow-through confirm notification: " + err.Error())
	}
}

func suppressFollowThroughNotification(store *followthrough.Store, notification followthrough.Notification, now time.Time) {
	// Fail first to refund the daily count the claim took, then clear the
	// pending note Fail recorded so the tick does not retry it.
	_ = store.FailNotification(notification.ItemID, notification.Fingerprint, notification.Summary, now)
	_, _ = store.UpdateItem(notification.ItemID, "watcher", func(item *followthrough.Item) error {
		item.PendingNotification = false
		item.PendingFingerprint = ""
		item.PendingKind = ""
		item.PendingSummary = ""
		return nil
	})
}

// followThroughNotificationMessage renders the message and its decision
// keyboard. Option cost, risk, and reversibility ride in the text, so
// the action the owner taps is the action that was shown.
func followThroughNotificationMessage(store *followthrough.Store, notification followthrough.Notification) (string, map[string]any) {
	text := strings.TrimSpace(notification.Text)
	if text == "" {
		text = notification.Title
		if notification.Summary != "" {
			text += ": " + notification.Summary
		}
	}
	options := notification.Options
	if notification.DecisionID != "" {
		if decision, err := store.GetDecision(notification.DecisionID); err == nil {
			if decision.Question != "" && !strings.Contains(text, decision.Question) {
				text += "\n\n" + decision.Question
			}
			if len(options) == 0 {
				options = decision.Options
			}
		}
	}
	var keyboard map[string]any
	if notification.DecisionID != "" && len(options) > 0 {
		keyboard = followThroughKeyboard(notification.DecisionID, options)
		for _, option := range options {
			text += "\n- " + option.Label
			if option.Action != "" {
				text += ": " + option.Action
			}
			var terms []string
			if option.Cost != "" {
				terms = append(terms, "cost: "+option.Cost)
			}
			if option.Risk != "" {
				terms = append(terms, "risk: "+option.Risk)
			}
			if option.Reversible {
				terms = append(terms, "reversible")
			} else {
				terms = append(terms, "not reversible")
			}
			text += " (" + strings.Join(terms, "; ") + ")"
		}
	}
	return truncateRunesSuffix(text, 3500, "\n... (truncated)"), keyboard
}

// followThroughKeyboard builds one button row per option. Callback data
// is ft:<decisionID>:<index>; a decision ID the store minted is 28
// chars, so the data is about 34 bytes, well inside Telegram's 64 byte
// limit. A caller-supplied ID too long for that falls back to a short
// hash reference the callback resolves by scanning the registry, which
// survives restarts with no mapping table to keep.
func followThroughKeyboard(decisionID string, options []followthrough.Option) map[string]any {
	rows := make([][]map[string]string, 0, len(options))
	for i, option := range options {
		rows = append(rows, []map[string]string{{
			"text":          truncateRunesSuffix(option.Label, 64, "..."),
			"callback_data": followThroughCallbackData(decisionID, i),
		}})
	}
	return map[string]any{"inline_keyboard": rows}
}

func followThroughCallbackData(decisionID string, index int) string {
	data := "ft:" + decisionID + ":" + strconv.Itoa(index)
	if len(data) <= 64 {
		return data
	}
	return "ft:" + followThroughDecisionRef(decisionID) + ":" + strconv.Itoa(index)
}

// followThroughDecisionRef is the short reference for an over-long
// decision ID: a truncated hash, deterministic across restarts.
func followThroughDecisionRef(decisionID string) string {
	sum := sha256.Sum256([]byte(decisionID))
	return "h" + hex.EncodeToString(sum[:])[:23]
}

// resolveFollowThroughDecision maps a callback reference back to its
// decision: the ID itself when it fits, else the one decision whose
// short reference matches. An ambiguous reference resolves to nothing.
func resolveFollowThroughDecision(store *followthrough.Store, ref string) (followthrough.Decision, error) {
	if decision, err := store.GetDecision(ref); err == nil {
		return decision, nil
	}
	decisions, err := store.ListDecisions("")
	if err != nil {
		return followthrough.Decision{}, err
	}
	var match *followthrough.Decision
	for i := range decisions {
		if followThroughDecisionRef(decisions[i].ID) != ref {
			continue
		}
		if match != nil {
			return followthrough.Decision{}, fmt.Errorf("ambiguous follow-through decision reference")
		}
		match = &decisions[i]
	}
	if match == nil {
		return followthrough.Decision{}, followthrough.ErrDecisionNotFound
	}
	return *match, nil
}

// Seams for tests. Production values are the real edit and wake.
var (
	followThroughEdit = editCallback
	followThroughWake = wakeFollowThroughSession
)

// handleFollowThroughCallback answers one ft: tap. Owner only, in the
// owner's private chat: a group tap never reaches here (ft: is not in
// the group-safe allowlist), and a non-owner tap is silence. The answer
// is recorded durably before anything runs, the buttons are stripped,
// and only then does the session wake, with an instruction bounded to
// the exact option shown. An already-answered, superseded, or expired
// decision edits the message to that fact and runs nothing.
func handleFollowThroughCallback(token string, q *callbackQuery) {
	owner := ownerID()
	chatID := q.Message.Chat.ID
	if owner <= 0 || q.From.ID != owner || chatID != owner {
		return
	}
	rest := strings.TrimPrefix(q.Data, "ft:")
	cut := strings.LastIndex(rest, ":")
	if cut <= 0 {
		followThroughEdit(token, chatID, q.Message.MessageID, "That follow-through button is not valid. Nothing was run.", nil)
		return
	}
	ref := rest[:cut]
	index, err := strconv.Atoi(rest[cut+1:])
	if err != nil || index < 0 {
		followThroughEdit(token, chatID, q.Message.MessageID, "That follow-through button is not valid. Nothing was run.", nil)
		return
	}
	store := FollowThroughStore()
	if store == nil {
		followThroughEdit(token, chatID, q.Message.MessageID, "Follow-through is turned off (CERAA_PROACTIVITY=off), so nothing was run.", nil)
		return
	}
	decision, err := resolveFollowThroughDecision(store, ref)
	if err != nil {
		followThroughEdit(token, chatID, q.Message.MessageID, "That follow-through decision is no longer available. Nothing was run.", nil)
		return
	}
	if index >= len(decision.Options) {
		followThroughEdit(token, chatID, q.Message.MessageID, "That follow-through option is no longer available. Nothing was run.", nil)
		return
	}
	option := decision.Options[index]
	eventID := ""
	if q.ID != "" {
		eventID = "tg-callback:" + q.ID
	}
	answered, item, chosen, err := store.AnswerDecisionEvent(eventID, decision.ID, option.ID,
		followthrough.ScopeOwner, strconv.FormatInt(owner, 10))
	if err != nil {
		switch {
		case errors.Is(err, followthrough.ErrDuplicateEvent):
			followThroughEdit(token, chatID, q.Message.MessageID, "Already recorded. Nothing was run twice.", nil)
		case errors.Is(err, followthrough.ErrDecisionNotPending):
			followThroughEdit(token, chatID, q.Message.MessageID, followThroughStaleDecisionText(store, decision.ID), nil)
		default:
			// A transient failure must not kill the button: restore the
			// message with its keyboard so the tap can be retried.
			logger.Warn("follow-through answer failed: " + err.Error())
			text := q.Message.Text
			if text == "" {
				text = decision.Question
			}
			followThroughEdit(token, chatID, q.Message.MessageID,
				text+"\n\nCould not record that tap. Try again.",
				followThroughKeyboard(decision.ID, decision.Options))
		}
		return
	}
	followThroughEdit(token, chatID, q.Message.MessageID,
		"✓ Chosen: "+chosen.Label+"\n"+item.Title, nil)
	// Holding, closing, or expiring is already recorded in the registry;
	// waking a session to redo it would only risk undoing the choice.
	switch item.State {
	case followthrough.StateHeld, followthrough.StateDone, followthrough.StateExpired:
		return
	}
	followThroughWake(token, owner, item, answered, chosen)
}

// followThroughStaleDecisionText states what a stale tap found, plainly.
func followThroughStaleDecisionText(store *followthrough.Store, decisionID string) string {
	decision, err := store.GetDecision(decisionID)
	if err != nil {
		return "That follow-through decision is no longer available. Nothing was run."
	}
	switch decision.State {
	case followthrough.DecisionAnswered:
		for _, option := range decision.Options {
			if option.ID == decision.AnswerOptionID {
				return "Already answered: " + option.Label + ". Nothing was run again."
			}
		}
		return "Already answered. Nothing was run again."
	case followthrough.DecisionSuperseded:
		return "That decision was superseded by a newer one, so this tap ran nothing."
	case followthrough.DecisionExpired:
		return "That decision expired without an answer, so this tap ran nothing. The item is held."
	default:
		return "That decision is no longer pending, so this tap ran nothing."
	}
}

// wakeFollowThroughSession queues the bounded instruction as its own run
// in the owner's private chat, against the item's session when it has
// one. It never steers into a live run: a chosen action queues behind
// whatever is running instead of riding into its context.
func wakeFollowThroughSession(token string, owner int64, item followthrough.Item, decision followthrough.Decision, option followthrough.Option) {
	prompt := followThroughWakePrompt(item, decision, option)
	chatTokens.Store(sessionKey(owner), token)
	chatDispatcher.EnqueueRun(sessionKey(owner), prompt, 0, func() {
		if err := handlePromptInAs(token, owner, prompt, 0, item.SessionID, "", runActor{userID: owner}); err != nil {
			logger.Warn("follow-through wake run failed: " + err.Error())
		}
	}, nil)
}

// followThroughWakePrompt is the bounded instruction. A tapped option is
// an instruction only for the exact action shown, so the prompt names
// that action and forbids everything beyond it.
func followThroughWakePrompt(item followthrough.Item, decision followthrough.Decision, option followthrough.Option) string {
	var b strings.Builder
	b.WriteString("Follow-through decision answered by the owner.\n")
	b.WriteString("Commitment: " + truncateRunesSuffix(item.Title, 200, "...") + "\n")
	if item.Objective != "" {
		b.WriteString("Objective: " + truncateRunesSuffix(item.Objective, 400, "...") + "\n")
	}
	if decision.Question != "" {
		b.WriteString("Question: " + truncateRunesSuffix(decision.Question, 300, "...") + "\n")
	}
	b.WriteString("Owner chose: \"" + option.Label + "\"")
	if option.Action != "" {
		b.WriteString(" (" + truncateRunesSuffix(option.Action, 300, "...") + ")")
	}
	b.WriteString(".\n")
	if len(item.PreparedArtifactRefs) > 0 {
		refs := item.PreparedArtifactRefs
		if len(refs) > 5 {
			refs = refs[:5]
		}
		b.WriteString("Prepared work: " + strings.Join(refs, ", ") + "\n")
	}
	b.WriteString("Do only that chosen action, exactly as shown. Do not do any other option, " +
		"and do not publish, spend, delete, message third parties, or widen scope beyond it. " +
		"If that exact action cannot be done safely, stop and report why instead of substituting another action.")
	return b.String()
}
