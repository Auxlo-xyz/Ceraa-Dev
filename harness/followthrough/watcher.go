package followthrough

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ProbeResult is what one deterministic probe learned. Fingerprint is the
// change identity: identical fingerprints mean nothing meaningful changed
// and the watcher stays silent. Summary is redacted, user-safe evidence.
type ProbeResult struct {
	Fingerprint    string
	Summary        string
	Cleared        bool // the blocker is gone
	Ready          bool // prepared or finished work needs attention
	Failed         bool // watched work failed or was lost
	DecisionNeeded bool
	Question       string
	Options        []Option
	BlockerKind    BlockerKind
}

// StateProbe is the shared shape for job, task, and health probes supplied
// by wiring over the existing scheduler, subagent, and health machinery.
type StateProbe struct {
	State   string
	Summary string
	Done    bool
	Failed  bool
	Cleared bool
}

// HTTPProbe is what the injected HTTP probe returns. Wiring must route the
// actual request through the existing egress guard; this package never
// dials on its own. BodyHash is a hash of a bounded body read, never the
// body itself.
type HTTPProbe struct {
	StatusCode int
	BodyHash   string
	Summary    string
}

// Probes are the injectable watch probes. Any of them may be nil; a watch
// kind with no probe is evidence of a wiring gap, recorded silently with
// backoff rather than alerted.
type Probes struct {
	// File overrides the built-in file probe.
	File func(path string) (ProbeResult, error)
	// HTTP performs an http_status probe through the egress guard.
	HTTP func(ctx context.Context, target string) (HTTPProbe, error)
	// Job reports scheduler job state by job ID.
	Job func(jobID string) (StateProbe, error)
	// Task reports subagent task state by task ID.
	Task func(taskID string) (StateProbe, error)
	// Health reports health state by target name.
	Health func(target string) (StateProbe, error)
	// Manual lets wiring supply evidence for manual watches. Without it a
	// manual watch is stable and silent until the item is updated.
	Manual func(it Item) (ProbeResult, error)
}

// Watcher is the deterministic tick loop. It loads due items only, runs
// cheap probes first, and costs zero model tokens when nothing changed.
type Watcher struct {
	Store  *Store
	Probes Probes
	// CommandTemplates is the allowlist for command watches, keyed by the
	// name an item stores as its watch target. A command watch can only
	// ever run one of these argv templates, never a shell string and never
	// anything from untrusted content.
	CommandTemplates map[string][]string
	// FileRoots, when set, confines file watches to these directories.
	// Wiring should always set it.
	FileRoots []string
	// CommandTimeout bounds one command probe. Default 30 seconds.
	CommandTimeout time.Duration
	// MaxPerTick bounds items probed per tick. Default 50.
	MaxPerTick int
	// MaxPreparationPerTick bounds preparation candidates surfaced per
	// tick. Default 3.
	MaxPreparationPerTick int
}

func (w *Watcher) policy() Policy { return w.Store.policy }

// Notification is one message for the delivery layer. The fingerprint is
// already claimed in the registry: deliver it, then ConfirmNotification on
// success or FailNotification on failure. Text carries no internal IDs.
type Notification struct {
	ItemID      string
	DecisionID  string
	Fingerprint string
	Kind        NotifyKind
	Scope       string
	SessionID   string
	ChatID      int64
	Title       string
	Summary     string
	Text        string
	Options     []Option
}

// TickError records one item's probe or persistence failure. A probe
// failure is evidence, not automatically an owner alert.
type TickError struct {
	ItemID string
	Err    error
}

// TickResult is everything one tick decided. Empty Notifications and empty
// PreparationCandidates is the normal, silent outcome.
type TickResult struct {
	Checked               int
	Changed               int
	Notifications         []Notification
	Pended                int
	Suppressed            int
	DecisionsCreated      []Decision
	PreparationCandidates []Item
	ExpiredDecisions      []Decision
	ExpiredItems          []Item
	Errors                []TickError
}

// Tick runs one watcher pass at now: expire what is due, flush pended
// notifications whose quiet, cap, or cooldown window has passed, probe due
// items, and surface preparation candidates. Every transition and claim is
// persisted before the result is returned, so a restart does not replay
// messages.
func (w *Watcher) Tick(ctx context.Context, now time.Time) (TickResult, error) {
	var result TickResult
	if w.Store == nil {
		return result, errors.New("nowhere to keep track of open things")
	}
	expiredDecisions, expiredItems, err := w.Store.ExpireDue(now)
	if err != nil {
		return result, err
	}
	result.ExpiredDecisions = expiredDecisions
	result.ExpiredItems = expiredItems
	for _, d := range expiredDecisions {
		w.notifyExpiry(&result, d.FollowThroughID, Fingerprint(d.FollowThroughID, "decision-expired", d.ID),
			"You did not answer in time, so I put this aside instead of asking again.", now)
	}
	for _, it := range expiredItems {
		w.notifyExpiry(&result, it.ID, Fingerprint(it.ID, "item-expired", it.LastFingerprint),
			"This sat too long, so I let it go.", now)
	}

	items, err := w.Store.ListAllItems()
	if err != nil {
		return result, err
	}
	handled := map[string]bool{}
	// Flush pended notifications first: they are older news than anything
	// this tick discovers.
	for _, it := range items {
		if !it.PendingNotification || it.PendingFingerprint == "" || !it.Open() {
			continue
		}
		kind := NotifyKind(it.PendingKind)
		if kind == "" {
			kind = NotifyChanged
		}
		verdict, claimed, err := w.Store.ClaimNotification(it.ID, kind, it.PendingFingerprint, it.PendingSummary, false, now)
		if err != nil {
			result.Errors = append(result.Errors, TickError{it.ID, err})
			continue
		}
		switch {
		case verdict.Send:
			result.Notifications = append(result.Notifications,
				w.buildNotification(claimed, kind, it.PendingFingerprint, it.PendingSummary, nil))
			handled[it.ID] = true
		case verdict.Pend:
			result.Pended++
		case verdict.Suppress:
			result.Suppressed++
			// A suppressed pending fingerprint will never send; clear it
			// so it does not pend forever.
			_, _ = w.Store.UpdateItem(it.ID, notificationActor, func(cur *Item) error {
				cur.PendingNotification = false
				cur.PendingFingerprint = ""
				cur.PendingKind = ""
				cur.PendingSummary = ""
				return nil
			})
		}
	}

	// Probe due items.
	due := make([]Item, 0, len(items))
	for _, it := range items {
		if handled[it.ID] || !it.Open() {
			continue
		}
		switch it.State {
		case StateWatching, StateBlocked, StateHeld:
		default:
			continue
		}
		if !it.NextCheckAt.IsZero() && it.NextCheckAt.After(now) {
			continue
		}
		due = append(due, it)
	}
	sort.SliceStable(due, func(i, j int) bool { return due[i].NextCheckAt.Before(due[j].NextCheckAt) })
	maxPerTick := w.MaxPerTick
	if maxPerTick <= 0 {
		maxPerTick = 50
	}
	if len(due) > maxPerTick {
		due = due[:maxPerTick]
	}
	changedIDs := map[string]bool{}
	for _, it := range due {
		if ctx.Err() != nil {
			break
		}
		// Re-read: expiry and pending flush may have moved this item.
		current, err := w.Store.GetItem(it.ID)
		if err != nil || !current.Open() {
			continue
		}
		switch current.State {
		case StateWatching, StateBlocked, StateHeld:
		default:
			continue
		}
		result.Checked++
		if current.State == StateHeld {
			w.reviewHeld(&result, current, now)
			continue
		}
		probe, err := w.probe(ctx, current, now)
		if err != nil {
			// Probe failure is evidence with backoff, never an alert by
			// itself, and never a state transition.
			result.Errors = append(result.Errors, TickError{current.ID, err})
			w.recordNoChange(current, Fingerprint("probe-error", string(current.WatchKind), errClass(err)), now, true)
			continue
		}
		if probe.Fingerprint == "" {
			probe.Fingerprint = Fingerprint(string(current.WatchKind), probe.Summary,
				strconv.FormatBool(probe.Cleared), strconv.FormatBool(probe.Failed))
		}
		probe.Summary = truncate(cleanText(probe.Summary), summaryCap)
		baseline := current.LastFingerprint == ""
		if probe.Fingerprint == current.LastFingerprint {
			// No change means no message. Back off and stay silent.
			w.recordNoChange(current, probe.Fingerprint, now, false)
			continue
		}
		if baseline && !probe.Cleared && !probe.Ready && !probe.Failed && !probe.DecisionNeeded {
			// First sight of a still-blocked item records the baseline
			// silently. Registration already told the owner once.
			w.recordBaseline(current, probe, now)
			continue
		}
		result.Changed++
		changedIDs[current.ID] = true
		w.applyChange(&result, current, probe, now)
	}

	// Preparation candidates: safe preparation that would help, bounded per
	// tick. Wiring starts the run and calls BeginPreparation; until then a
	// never-prepared item keeps surfacing, which is the point.
	maxPrep := w.MaxPreparationPerTick
	if maxPrep <= 0 {
		maxPrep = 3
	}
	fresh, err := w.Store.ListAllItems()
	if err == nil {
		for _, it := range fresh {
			if len(result.PreparationCandidates) >= maxPrep {
				break
			}
			if it.PrepareHint == "" || !it.Open() {
				continue
			}
			if it.State != StateWatching && it.State != StateBlocked {
				continue
			}
			if CheckAuthority(it, ActionPreparePack) != nil {
				continue
			}
			neverPrepared := it.LastPreparedAt.IsZero()
			if neverPrepared || changedIDs[it.ID] || it.PreparedFingerprint != it.LastFingerprint {
				result.PreparationCandidates = append(result.PreparationCandidates, it)
			}
		}
	}
	return result, nil
}

func errClass(err error) string {
	if errors.Is(err, ErrWatchNotAllowlisted) {
		return "not-allowlisted"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "not-exist"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "probe-failed"
}

func (w *Watcher) notifyExpiry(result *TickResult, itemID, fingerprint, summary string, now time.Time) {
	it, err := w.Store.GetItem(itemID)
	if err != nil || !it.Announced {
		// Expiry closes the loop only for items the owner was told about.
		return
	}
	verdict, claimed, err := w.Store.ClaimNotification(itemID, NotifyExpiry, fingerprint, summary, false, now)
	if err != nil {
		result.Errors = append(result.Errors, TickError{itemID, err})
		return
	}
	switch {
	case verdict.Send:
		result.Notifications = append(result.Notifications,
			w.buildNotification(claimed, NotifyExpiry, fingerprint, summary, nil))
	case verdict.Pend:
		result.Pended++
	case verdict.Suppress:
		result.Suppressed++
	}
}

func (w *Watcher) reviewHeld(result *TickResult, it Item, now time.Time) {
	// A held item reaching its review time batches into one quiet note,
	// fingerprinted by day so it cannot repeat, then waits again.
	fingerprint := Fingerprint(it.ID, "held-review", now.In(w.policy().Location).Format("2006-01-02"))
	summary := "Coming back to this. Do you still want it?"
	_, _ = w.Store.UpdateItem(it.ID, reconcileActor, func(cur *Item) error {
		cur.NextCheckAt = now.Add(w.policy().MaxBackoff)
		cur.LastCheckedAt = now
		return nil
	})
	verdict, claimed, err := w.Store.ClaimNotification(it.ID, NotifyReview, fingerprint, summary, false, now)
	if err != nil {
		result.Errors = append(result.Errors, TickError{it.ID, err})
		return
	}
	switch {
	case verdict.Send:
		result.Notifications = append(result.Notifications,
			w.buildNotification(claimed, NotifyReview, fingerprint, summary, nil))
	case verdict.Pend:
		result.Pended++
	case verdict.Suppress:
		result.Suppressed++
	}
}

// recordNoChange updates check bookkeeping and backs off. It never
// notifies and never transitions.
func (w *Watcher) recordNoChange(it Item, fingerprint string, now time.Time, probeFailed bool) {
	_, _ = w.Store.UpdateItem(it.ID, reconcileActor, func(cur *Item) error {
		cur.LastCheckedAt = now
		cur.BackoffLevel++
		cur.NextCheckAt = now.Add(w.policy().IntervalFor(*cur))
		if probeFailed && cur.LastFingerprint == "" {
			// Keep the error fingerprint only as a baseline so a repeated
			// identical failure stays silent too.
			cur.LastFingerprint = fingerprint
		}
		return nil
	})
}

func (w *Watcher) recordBaseline(it Item, probe ProbeResult, now time.Time) {
	_, _ = w.Store.UpdateItem(it.ID, reconcileActor, func(cur *Item) error {
		cur.LastFingerprint = probe.Fingerprint
		cur.LastCheckedAt = now
		cur.LastProbeSummary = probe.Summary
		cur.NextCheckAt = now.Add(w.policy().IntervalFor(*cur))
		return nil
	})
}

// applyChange persists a changed probe outcome and claims its notification.
func (w *Watcher) applyChange(result *TickResult, it Item, probe ProbeResult, now time.Time) {
	kind := NotifyChanged
	summary := probe.Summary
	if summary == "" {
		summary = "Something moved on this."
	}
	// Decision first: the durable record exists before any message.
	if probe.DecisionNeeded && len(probe.Options) > 0 {
		question := probe.Question
		if question == "" {
			question = "What do you want to do about \"" + it.Title + "\"?"
		}
		decision, updated, err := w.Store.CreateDecision(Decision{
			FollowThroughID:      it.ID,
			Question:             question,
			ContextSummary:       summary,
			Options:              probe.Options,
			PreparedArtifactRefs: it.PreparedArtifactRefs,
		})
		if err == nil {
			result.DecisionsCreated = append(result.DecisionsCreated, decision)
			_, _ = w.Store.UpdateItem(it.ID, reconcileActor, func(cur *Item) error {
				cur.LastFingerprint = probe.Fingerprint
				cur.LastCheckedAt = now
				cur.LastChangedAt = now
				cur.LastProbeSummary = summary
				cur.BackoffLevel = 0
				cur.NextCheckAt = now.Add(w.policy().IntervalFor(*cur))
				return nil
			})
			w.claim(result, updated, NotifyDecision, probe.Fingerprint, summary, &decision, now)
			return
		}
		result.Errors = append(result.Errors, TickError{it.ID, err})
		// Fall through to a ready notification rather than losing the change.
		probe.Ready = true
	}

	var updated Item
	err := w.Store.mutate(func(doc *registry) (bool, error) {
		cur := findItem(doc, it.ID)
		if cur == nil {
			return false, ErrItemNotFound
		}
		prev := cur.LastFingerprint
		cur.LastFingerprint = probe.Fingerprint
		cur.LastCheckedAt = now
		cur.LastChangedAt = now
		cur.LastProbeSummary = summary
		cur.BackoffLevel = 0
		cur.NextCheckAt = now.Add(w.policy().IntervalFor(*cur))
		switch {
		case probe.Failed:
			cur.BlockerKind = BlockerFailedWork
			if probe.BlockerKind != "" {
				cur.BlockerKind = probe.BlockerKind
			}
			cur.BlockerSummary = summary
			kind = NotifyFailedWork
			if CanTransition(cur.State, StateBlocked) && cur.State != StateBlocked {
				recordTransition(cur, StateBlocked, reconcileActor, summary, prev, probe.Fingerprint, now)
			}
		case probe.Cleared && cur.AuthorityLevel == AuthorityResumeApprovedWork:
			cur.BlockerKind = ""
			cur.BlockerSummary = ""
			kind = NotifyBlockerCleared
			if CanTransition(cur.State, StateResumed) {
				recordTransition(cur, StateResumed, reconcileActor, summary, prev, probe.Fingerprint, now)
			}
		case probe.Cleared || probe.Ready:
			if probe.Cleared {
				cur.BlockerKind = ""
				cur.BlockerSummary = ""
				kind = NotifyBlockerCleared
			} else {
				kind = NotifyReady
			}
			if CanTransition(cur.State, StateReady) && cur.State != StateReady {
				recordTransition(cur, StateReady, reconcileActor, summary, prev, probe.Fingerprint, now)
			}
		default:
			// Changed evidence, still blocked. One quiet note, deduped by
			// fingerprint and bounded by cap, quiet hours, and cooldown.
			if probe.BlockerKind != "" {
				cur.BlockerKind = probe.BlockerKind
			}
			cur.BlockerSummary = summary
			kind = NotifyChanged
		}
		cur.UpdatedAt = now
		updated = *cur
		return true, nil
	})
	if err != nil {
		result.Errors = append(result.Errors, TickError{it.ID, err})
		return
	}
	w.claim(result, updated, kind, probe.Fingerprint, summary, nil, now)
}

func (w *Watcher) claim(result *TickResult, it Item, kind NotifyKind, fingerprint, summary string, decision *Decision, now time.Time) {
	verdict, claimed, err := w.Store.ClaimNotification(it.ID, kind, fingerprint, summary, kind == NotifySafety, now)
	if err != nil {
		result.Errors = append(result.Errors, TickError{it.ID, err})
		return
	}
	switch {
	case verdict.Send:
		result.Notifications = append(result.Notifications,
			w.buildNotification(claimed, kind, fingerprint, summary, decision))
	case verdict.Pend:
		result.Pended++
	case verdict.Suppress:
		result.Suppressed++
	}
}

func (w *Watcher) buildNotification(it Item, kind NotifyKind, fingerprint, summary string, decision *Decision) Notification {
	n := Notification{
		ItemID:      it.ID,
		Fingerprint: fingerprint,
		Kind:        kind,
		Scope:       NormalizeScope(it.OwnerScope),
		SessionID:   it.SessionID,
		ChatID:      it.ChatID,
		Title:       it.Title,
		Summary:     truncate(cleanText(summary), summaryCap),
	}
	if decision != nil {
		n.DecisionID = decision.ID
		n.Options = decision.Options
	} else if it.DecisionID != "" && kind == NotifyDecision {
		if d, err := w.Store.GetDecision(it.DecisionID); err == nil && d.State == DecisionPending {
			n.DecisionID = d.ID
			n.Options = d.Options
		}
	}
	var b strings.Builder
	b.WriteString(cleanText(it.Title))
	if n.Summary != "" {
		b.WriteString(": ")
		b.WriteString(n.Summary)
		if !strings.HasSuffix(n.Summary, ".") {
			b.WriteString(".")
		}
	}
	if decision != nil && decision.Question != "" {
		b.WriteString(" ")
		b.WriteString(cleanText(decision.Question))
	}
	if len(it.PreparedArtifactRefs) > 0 && (kind == NotifyReady || kind == NotifyDecision || kind == NotifyBlockerCleared) {
		b.WriteString(" I have something ready to show you.")
	}
	n.Text = truncate(b.String(), 1000)
	return n
}

// probe runs the deterministic probe for one item.
func (w *Watcher) probe(ctx context.Context, it Item, now time.Time) (ProbeResult, error) {
	switch it.WatchKind {
	case WatchTime, "":
		return w.probeTime(it, now), nil
	case WatchFile:
		if w.Probes.File != nil {
			return w.Probes.File(it.WatchTarget)
		}
		return w.probeFile(it)
	case WatchCommand:
		return w.probeCommand(ctx, it)
	case WatchHTTPStatus:
		return w.probeHTTP(ctx, it)
	case WatchJobState:
		if w.Probes.Job == nil {
			return ProbeResult{}, errors.New("nothing set up to check that scheduled job")
		}
		sp, err := w.Probes.Job(it.WatchTarget)
		return stateProbeResult("job", it, sp), err
	case WatchTaskState:
		if w.Probes.Task == nil {
			return ProbeResult{}, errors.New("nothing set up to check that background work")
		}
		sp, err := w.Probes.Task(it.WatchTarget)
		return stateProbeResult("task", it, sp), err
	case WatchHealthState:
		if w.Probes.Health == nil {
			return ProbeResult{}, errors.New("nothing set up to check how things are running")
		}
		sp, err := w.Probes.Health(it.WatchTarget)
		return stateProbeResult("health", it, sp), err
	case WatchManual:
		if w.Probes.Manual != nil {
			return w.Probes.Manual(it)
		}
		return ProbeResult{
			Fingerprint: Fingerprint("manual", it.ID, string(it.State), it.BlockerSummary),
			Summary:     it.BlockerSummary,
		}, nil
	}
	return ProbeResult{}, fmt.Errorf("I do not know how to watch for %q", it.WatchKind)
}

func stateProbeResult(kind string, it Item, sp StateProbe) ProbeResult {
	summary := sp.Summary
	if summary == "" {
		switch {
		case sp.Failed:
			summary = "That did not work out."
		case sp.Done || sp.Cleared:
			summary = "That is done."
		default:
			summary = "Still working on that."
		}
	}
	return ProbeResult{
		Fingerprint: Fingerprint(kind, it.WatchTarget, sp.State,
			strconv.FormatBool(sp.Done), strconv.FormatBool(sp.Failed), strconv.FormatBool(sp.Cleared)),
		Summary: summary,
		Cleared: sp.Cleared || sp.Done,
		Ready:   sp.Done,
		Failed:  sp.Failed,
	}
}

func (w *Watcher) probeTime(it Item, now time.Time) ProbeResult {
	target := it.NextCheckAt
	if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(it.WatchTarget)); err == nil {
		target = parsed
	}
	reached := !target.IsZero() && !now.Before(target)
	summary := "Not time to check this yet."
	if reached {
		summary = "Time to check this again."
	}
	return ProbeResult{
		Fingerprint: Fingerprint("time", it.ID, target.Format(time.RFC3339), strconv.FormatBool(reached)),
		Summary:     summary,
		Cleared:     reached,
		Ready:       reached,
	}
}

func (w *Watcher) probeFile(it Item) (ProbeResult, error) {
	path := strings.TrimSpace(it.WatchTarget)
	if path == "" {
		return ProbeResult{}, errors.New("no file named to watch for")
	}
	if len(w.FileRoots) > 0 {
		if err := w.checkFileRoots(path); err != nil {
			return ProbeResult{}, err
		}
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ProbeResult{
			Fingerprint: Fingerprint("file", path, "missing"),
			Summary:     "The file I am watching for has not shown up yet.",
		}, nil
	}
	if err != nil {
		return ProbeResult{}, err
	}
	parts := []string{"file", path, strconv.FormatInt(info.Size(), 10),
		strconv.FormatInt(info.ModTime().UnixNano(), 10)}
	if info.Mode().IsRegular() && info.Size() <= 1<<20 {
		if data, err := os.ReadFile(path); err == nil {
			sum := sha256.Sum256(data)
			parts = append(parts, hex.EncodeToString(sum[:]))
		}
	}
	return ProbeResult{
		Fingerprint: Fingerprint(parts...),
		Summary:     "The file I was watching for is here.",
		Cleared:     true,
		Ready:       true,
	}, nil
}

func (w *Watcher) checkFileRoots(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	for _, root := range w.FileRoots {
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
			rootAbs = resolved
		}
		if abs == rootAbs || strings.HasPrefix(abs, rootAbs+string(filepath.Separator)) {
			return nil
		}
	}
	return fmt.Errorf("%w: that file is outside the places I may look", ErrScopeViolation)
}

// limitedBuffer bounds command output kept for fingerprinting.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.limit - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *Watcher) probeCommand(ctx context.Context, it Item) (ProbeResult, error) {
	name := strings.TrimSpace(it.WatchTarget)
	argv, ok := w.CommandTemplates[name]
	if !ok || len(argv) == 0 {
		// Commands come from the allowlist or not at all. A target planted
		// by untrusted content is never executed.
		return ProbeResult{}, fmt.Errorf("%w: %q", ErrWatchNotAllowlisted, name)
	}
	timeout := w.CommandTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := append(append([]string{}, argv[1:]...), it.WatchArgs...)
	cmd := exec.CommandContext(runCtx, argv[0], args...)
	out := &limitedBuffer{limit: 8192}
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else if runCtx.Err() != nil {
			return ProbeResult{}, runCtx.Err()
		} else {
			// The command could not start at all, for example a missing
			// runner binary. That is the blocked state itself, recorded
			// as evidence with a stable fingerprint.
			return ProbeResult{
				Fingerprint: Fingerprint("command", name, "unavailable"),
				Summary:     name + " is not available yet.",
			}, nil
		}
	}
	sum := sha256.Sum256(out.buf.Bytes())
	cleared := exitCode == 0
	summary := name + " ran and hit a problem."
	if cleared {
		summary = name + " is available now."
	}
	return ProbeResult{
		Fingerprint: Fingerprint("command", name, strconv.Itoa(exitCode), hex.EncodeToString(sum[:]),
			strings.Join(it.WatchArgs, "\x00")),
		Summary: summary,
		Cleared: cleared,
		Ready:   cleared,
	}, nil
}

func (w *Watcher) probeHTTP(ctx context.Context, it Item) (ProbeResult, error) {
	if w.Probes.HTTP == nil {
		return ProbeResult{}, errors.New("nothing set up to check that service")
	}
	hp, err := w.Probes.HTTP(ctx, it.WatchTarget)
	if err != nil {
		return ProbeResult{}, err
	}
	class := hp.StatusCode / 100
	cleared := hp.StatusCode >= 200 && hp.StatusCode < 400
	summary := hp.Summary
	if summary == "" {
		summary = "That service answered, but not the way we hoped."
	}
	return ProbeResult{
		Fingerprint: Fingerprint("http", it.WatchTargetRedacted, strconv.Itoa(class),
			strconv.Itoa(hp.StatusCode), hp.BodyHash),
		Summary: summary,
		Cleared: cleared,
		Ready:   cleared,
	}, nil
}
