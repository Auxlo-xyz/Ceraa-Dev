package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"ceraa/harness/followthrough"
	"ceraa/harness/goal"
	"ceraa/harness/operation"
	"ceraa/internal/envs"
	"ceraa/internal/proactivity"
)

// GoalTool is always in context: one tool, objective plus brief plan string.
type GoalTool struct{}

func (t *GoalTool) Name() string { return "goal" }
func (t *GoalTool) Description() string {
	return "Persistent goal and plan. Objective+plan set it; status completed/paused/blocked wins over objective/plan and closes/pauses/blocks it, reason why. Empty reads."
}
func (t *GoalTool) Schema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"objective": map[string]any{"type": "string"},
		"plan":      map[string]any{"type": "string"},
		"status":    map[string]any{"type": "string", "enum": []string{"active", "paused", "completed", "blocked"}},
		"reason":    map[string]any{"type": "string"},
	}}
}
func (t *GoalTool) Translate(args map[string]any) (operation.Spec, error) {
	if args == nil {
		args = map[string]any{}
	}
	spec := operation.Spec{Type: "goal", Args: map[string]any{}}
	if _, ok := args["plan"]; !ok {
		if todos, ok := args["todos"]; ok {
			if parsed, err := goal.ParseTodos(todos); err == nil {
				var lines []string
				for _, t := range parsed {
					lines = append(lines, "- ["+string(t.Status)+"] "+t.Content)
				}
				args["plan"] = strings.Join(lines, "\n")
			}
		}
	}
	for _, f := range []string{"invariants", "decisions"} {
		if v, ok := args[f]; ok {
			spec.Args[f] = v
		}
	}
	for _, f := range []string{"objective", "plan", "status", "reason"} {
		if v, ok := args[f].(string); ok {
			spec.Args[f] = v
		}
	}
	if spec.Args["status"] == "completed" && strings.TrimSpace(envs.Get("VERIFY_COMMAND")) != "" {
		spec.Args["timeout"] = verifySpecTimeout
	}
	return spec, nil
}
func (t *GoalTool) TranslateResult(op operation.Operation) string { return op.Output }
func (t *GoalTool) Run(spec operation.Spec) (string, error)       { return runGoal(spec) }

func runGoal(spec operation.Spec) (string, error) {
	dir, _ := spec.Args["goal_dir"].(string)
	store, err := goal.New(dir)
	if err != nil {
		return "", err
	}
	// The goal is scoped to the session: two sessions sharing a goal store
	// keep separate records, so one session's create_goal or todowrite can
	// no longer overwrite another session's plan. The runner stamps every
	// tool call's session_id, so the id here is this session's.
	sessionID, _ := spec.Args["session_id"].(string)
	key := goal.SessionKey(sessionID)
	current, exists, err := store.Load(key)
	if err != nil {
		return "", err
	}
	action := "get"
	// A non-active status is the caller's intent for this call and wins over
	// objective/plan fields carried along with it. Models commonly redeclare
	// the goal while closing it; treating that as a fresh create flipped a
	// completed goal straight back to active and the close never stuck.
	if status, _ := spec.Args["status"].(string); status == string(goal.StatusCompleted) || status == string(goal.StatusPaused) || status == string(goal.StatusBlocked) {
		action = "update"
	} else if obj, _ := spec.Args["objective"].(string); strings.TrimSpace(obj) != "" {
		action = "create"
	} else if _, ok := spec.Args["status"]; ok {
		action = "update"
	} else if _, ok := spec.Args["plan"]; ok {
		if exists && strings.TrimSpace(current.Objective) != "" {
			action = "update"
		} else {
			action = "create"
		}
	} else if _, ok := spec.Args["reason"]; ok && exists {
		action = "update"
	} else if _, ok := spec.Args["todos"]; ok && exists {
		action = "update"
	}
	switch action {
	case "create":
		objective, _ := spec.Args["objective"].(string)
		resetPlan := false
		// The plan belongs to the objective it was written for. Re-declaring
		// the same objective keeps it, and a plan no objective has claimed yet
		// belongs to whatever comes next.
		previousObjective := ""
		var previousPlan []goal.Todo
		wasActive := false
		if exists {
			previousObjective = strings.TrimSpace(current.Objective)
			previousPlan = current.Todos
			wasActive = current.Status == goal.StatusActive
		}
		if wasActive {
			current.Objective = objective
			current.Status = goal.StatusActive
			current.Reason = ""
		} else {
			current = goal.Goal{Objective: objective, Status: goal.StatusActive}
		}
		changed := previousObjective != "" && previousObjective != strings.TrimSpace(objective)
		if previousObjective == "" || previousObjective == strings.TrimSpace(objective) {
			current.Todos = previousPlan
		} else if !resetPlan && wasActive {
			// A reworded objective keeps what the work settled: the plan, the
			// invariants and the decisions. Rewording and new work look the
			// same from here, and wiping is the step this path cannot undo,
			// so the caller is told the keep and decides with reset:true.
		} else {
			// A reset - or a goal replacing one that was not active - starts
			// clean. The old goal's plan, invariants and decisions were
			// settled for the work it described; carrying them onto different
			// work silently locks one objective's architecture onto another.
			current.Todos = nil
			current.Invariants = nil
			current.Decisions = nil
		}
		// A create that carries its own plan, invariants or decisions writes
		// them in this same call: the ceremony no longer needs a second
		// update_goal turn, and what the caller passed outranks what the
		// previous objective left behind.
		carriedPlan := false
		if plan, ok := spec.Args["plan"].(string); ok {
			current.Plan = plan
			carriedPlan = true
		}
		if raw, ok := spec.Args["invariants"]; ok {
			if v, err := goal.ParseInvariants(raw); err == nil {
				current.Invariants = v
			}
		}
		if raw, ok := spec.Args["decisions"]; ok {
			if v, err := goal.ParseDecisions(raw); err == nil {
				current.Decisions = v
			}
		}
		saved, err := store.Save(key, current)
		if err != nil {
			return "", err
		}
		markGoalBoundary(spec)
		followThroughGoal(spec, key, saved)
		if changed && wasActive && !resetPlan && !carriedPlan {
			return encodeGoalWithNote(saved, fmt.Sprintf(
				"objective changed; the previous objective's plan (%d items), invariants and decisions were kept. Call goal with a new plan to start clean.",
				len(previousPlan))), nil
		}
		return encodeGoal(saved), nil
	case "get":
		if !exists {
			return "No persistent goal exists.", nil
		}
		// A record with no objective is a plan written before any objective
		// existed (todowrite creates the record to carry the plan). Answering
		// with it raw reads as an active goal with an empty objective, which is
		// not what it is: there is a plan and no goal yet.
		if strings.TrimSpace(current.Objective) == "" {
			current.MigratePlan()
			if strings.TrimSpace(current.Plan) == "" {
				return "No goal has been set yet. No plan yet.", nil
			}
			current.MigratePlan()
			return "No goal has been set yet.\nCurrent plan:\n" + current.Plan, nil
		}
		return encodeGoal(current), nil
	case "update":
		if !exists {
			// A terminal status carrying its objective can close a goal that
			// was never separately created; without an objective there is
			// nothing to update.
			objective, _ := spec.Args["objective"].(string)
			if strings.TrimSpace(objective) == "" {
				return "", fmt.Errorf("no persistent goal exists")
			}
			current = goal.Goal{Objective: objective, Status: goal.StatusActive}
			exists = true
		}
		if objective, _ := spec.Args["objective"].(string); strings.TrimSpace(objective) != "" {
			current.Objective = objective
		}
		// A status change owns its reason: the call that moves the goal states
		// why, and one that says nothing means there is no longer one. A
		// plan-only update is not about the reason at all and must not clear it.
		if status, ok := spec.Args["status"].(string); ok && status != "" {
			current.Status = goal.Status(status)
			current.Reason, _ = spec.Args["reason"].(string)
		} else if reason, ok := spec.Args["reason"].(string); ok && reason != "" {
			current.Reason = reason
		}
		if plan, ok := spec.Args["plan"].(string); ok {
			current.Plan = plan
		}
		if raw, ok := spec.Args["todos"]; ok {
			if v, err := goal.ParseTodos(raw); err == nil {
				current.Todos = v
			}
		}
		if raw, ok := spec.Args["invariants"]; ok {
			if v, err := goal.ParseInvariants(raw); err == nil {
				current.Invariants = v
			}
		}
		if raw, ok := spec.Args["decisions"]; ok {
			if v, err := goal.ParseDecisions(raw); err == nil {
				current.Decisions = v
			}
		}
		// The completion gate reads the merged state, so a call that closes
		// its own todos and declares the goal done in one breath is judged on
		// what the record would say, not on what it carried in. Todos the
		// final call leaves open fold closed with a note rather than costing
		// a close-out round trip first: status completed is the model saying
		// the work is done, and the record keeps the fold visible.
		var foldNote string
		if requested, _ := spec.Args["status"].(string); requested == string(goal.StatusCompleted) {
			note, err := gateCompletion(&current)
			if err != nil {
				return "", err
			}
			foldNote = note
		}
		if raw, ok := spec.Args["deadline"].(string); ok {
			at, err := parseGoalTime("deadline", raw)
			if err != nil {
				return "", err
			}
			current.Deadline = at
		}
		if raw, ok := spec.Args["target_end_at"].(string); ok {
			at, err := parseGoalTime("target_end_at", raw)
			if err != nil {
				return "", err
			}
			current.TargetEndAt = at
		}
		if raw, ok := spec.Args["run_budget_duration"].(string); ok {
			if strings.TrimSpace(raw) == "" {
				current.RunBudgetDuration = 0
			} else if d, perr := time.ParseDuration(raw); perr == nil {
				current.RunBudgetDuration = d
			} else {
				return "", fmt.Errorf("run_budget_duration: %w", perr)
			}
		}
		saved, err := store.Save(key, current)
		if err != nil {
			return "", err
		}
		markGoalBoundary(spec)
		followThroughGoal(spec, key, saved)
		if foldNote != "" {
			return encodeGoalWithNote(saved, foldNote), nil
		}
		return encodeGoal(saved), nil
	default:
		return "", fmt.Errorf("unknown goal action")
	}
}

// gateCompletion folds plan items a completion call leaves open and refuses
// status completed only while the workspace has been edited past the last
// verified pass. Folding keeps a final update_goal with a reason a one-call
// close: the still-open todos become completed and the result names them, so
// the record shows what was folded instead of the model paying an extra
// round trip to close bookkeeping its completion already declared done. With
// CERAA_VERIFY_COMMAND configured the gate runs that command itself and
// stamps a pass, so a legitimate completion is one update_goal call rather
// than a verify-then-update ceremony; a failing check returns the command's
// output tail instead of the goal.
func gateCompletion(current *goal.Goal) (string, error) {
	var folded []string
	for i := range current.Todos {
		todo := &current.Todos[i]
		if todo.Status == goal.TodoPending || todo.Status == goal.TodoInProgress {
			todo.Status = goal.TodoCompleted
			folded = append(folded, todo.Content)
		}
	}
	var note string
	if len(folded) > 0 {
		note = fmt.Sprintf("status completed folded %d still-open todo(s) closed automatically: %s.",
			len(folded), strings.Join(folded, "; "))
	}
	cmd := strings.TrimSpace(envs.Get("VERIFY_COMMAND"))
	if cmd == "" {
		return note, nil
	}
	if !operation.LastMutationAt().After(operation.LastVerifiedAt()) {
		return note, nil
	}
	if err := runVerification(cmd); err != nil {
		return "", err
	}
	return note, nil
}

const (
	// verifyTimeout bounds the gate's verification command. Builds are slow
	// on a low-memory box, so this sits above a full Ceraa build, but it is
	// not unbounded: a hung command must not pin the goal tool forever.
	verifyTimeout     = 30 * time.Minute
	verifyOutputTail  = 1500
	verifySpecTimeout = 1800
)

func runVerification(cmd string) error {
	ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
	defer cancel()
	// Script on stdin, not argv: the process list is world-readable.
	c := exec.CommandContext(ctx, "sh", "-s")
	c.Stdin = strings.NewReader("{\n" + cmd + "\n} </dev/null\n")
	if root := envs.Get("WORKSPACE_ROOT"); root != "" {
		c.Dir = root
	}
	out, err := c.CombinedOutput()
	if err == nil {
		_ = operation.MarkWorkspaceVerified()
		return nil
	}
	tail := string(out)
	if len(tail) > verifyOutputTail {
		tail = "..." + tail[len(tail)-verifyOutputTail:]
	}
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("goal cannot be completed: verification command timed out after %s. Last output:\n%s", verifyTimeout, tail)
	}
	return fmt.Errorf("goal cannot be completed: verification command failed (%s). Last output:\n%s", err, tail)
}

// markGoalBoundary draws a rollback boundary after a saved goal checkpoint:
// the workspace state a goal just blessed is what a later thrash rollback
// restores to. A failed boundary draw costs nothing here - the next run
// start draws one anyway - so the error is deliberately dropped.
func markGoalBoundary(spec operation.Spec) {
	sessionID, _ := spec.Args["session_id"].(string)
	_ = operation.MarkRollbackBoundaryForSession(sessionID)
}

// parseGoalTime reads one of the goal's optional date-time fields. An empty
// value clears the field; anything else must parse as RFC3339, because a
// silently ignored deadline is worse than a refused update.
func parseGoalTime(field, raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return &at, nil
}

func encodeGoal(value goal.Goal) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// goalCreateResult wraps a created goal with an optional caller-facing note,
// so a keep the caller did not ask for is stated in the result they read
// rather than decided for them.
type goalCreateResult struct {
	Goal goal.Goal `json:"goal"`
	Note string    `json:"note,omitempty"`
}

func encodeGoalWithNote(value goal.Goal, note string) string {
	data, _ := json.Marshal(goalCreateResult{Goal: value, Note: note})
	return string(data)
}

// followThroughGoal mirrors a saved goal into the follow-through
// registry. A blocked goal registers (or refreshes) one watching item
// so the commitment is watched and prepared instead of parked in the
// transcript; a completed goal closes its item, and an active or
// paused goal holds it. Every error is dropped: the goal save already
// succeeded, and the registry must never fail the tool call that
// recorded the work.
//
// Scope comes from the runner-stamped memory_scope and is fail-closed:
// an empty, none, or shared scope registers nothing, because a
// commitment whose owner cannot be named must not be planted in
// someone else's registry. The runner always stamps a resolved scope,
// so empty only happens off the runner path.
func followThroughGoal(spec operation.Spec, key string, saved goal.Goal) {
	if !proactivity.Enabled() {
		return
	}
	scope, _ := spec.Args["memory_scope"].(string)
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == followthrough.ScopeNone || scope == followthrough.ScopeShared {
		return
	}
	sessionID, _ := spec.Args["session_id"].(string)
	store := proactivity.Store()
	switch saved.Status {
	case goal.StatusBlocked:
		kind, target := inferGoalWatch(saved.Reason)
		blockerKind := followthrough.BlockerUnknown
		if target != "" {
			blockerKind = followthrough.BlockerMissingInput
		}
		role := followthrough.RoleOwner
		if scope != followthrough.ScopeOwner {
			// Least privilege: a group goal never becomes owner work,
			// and its creator is not assumed to be the owner.
			role = followthrough.RoleMember
		}
		item, created, err := store.UpsertBySource(followthrough.Item{
			OwnerScope:     scope,
			SessionID:      sessionID,
			Title:          goalFollowThroughTitle(saved.Objective),
			Objective:      saved.Objective,
			SourceKind:     followthrough.SourceGoal,
			SourceID:       key,
			State:          followthrough.StateWatching,
			CreatorRole:    role,
			BlockerKind:    blockerKind,
			BlockerSummary: saved.Reason,
			WatchKind:      kind,
			WatchTarget:    target,
			AuthorityLevel: followthrough.AuthorityPrepare,
			PrepareHint:    "draft next-step pack for when the blocker clears",
		})
		if err != nil || created {
			return
		}
		// An item left held by an earlier pause, or watching with a
		// stale blocker, is refreshed in place: re-blocking the goal
		// is the same commitment with new evidence, not a second one.
		_, _ = store.UpdateItem(item.ID, "goal", func(cur *followthrough.Item) error {
			cur.Title = goalFollowThroughTitle(saved.Objective)
			cur.Objective = saved.Objective
			cur.SessionID = sessionID
			cur.BlockerKind = blockerKind
			cur.BlockerSummary = saved.Reason
			cur.WatchKind = kind
			cur.WatchTarget = target
			cur.WatchTargetRedacted = followthrough.RedactTarget(target)
			cur.PrepareHint = "draft next-step pack for when the blocker clears"
			cur.State = followthrough.StateWatching
			return nil
		})
	case goal.StatusCompleted:
		transitionGoalFollowThrough(store, scope, key, followthrough.StateDone, "goal completed")
	case goal.StatusActive, goal.StatusPaused:
		transitionGoalFollowThrough(store, scope, key, followthrough.StateHeld, "goal "+string(saved.Status))
	}
}

// transitionGoalFollowThrough moves the open item registered for one
// goal, if there is one. Lookup is scope-bound through ListItems, so a
// goal in one scope can never close another scope's commitment.
func transitionGoalFollowThrough(store *followthrough.Store, scope, key string, to followthrough.State, reason string) {
	items, err := store.ListItems(scope)
	if err != nil {
		return
	}
	for _, item := range items {
		if item.Open() && item.SourceKind == followthrough.SourceGoal && item.SourceID == key {
			_, _ = store.Transition(item.ID, to, "goal", reason)
			return
		}
	}
}

func goalFollowThroughTitle(objective string) string {
	title := strings.Join(strings.Fields(objective), " ")
	if title == "" {
		return "Blocked goal"
	}
	const max = 120
	if len(title) <= max {
		return title
	}
	cut := title[:max-3]
	for !utf8.ValidString(cut) && len(cut) > 0 {
		cut = cut[:len(cut)-1]
	}
	return strings.TrimSpace(cut) + "..."
}

var (
	goalWatchQuotedRe  = regexp.MustCompile("`([A-Za-z0-9][A-Za-z0-9_./-]*)`")
	goalWatchNamedRe   = regexp.MustCompile(`(?i)\b(?:command|runner|binary|tool)\s+["']?([A-Za-z0-9][A-Za-z0-9_./-]*)["']?\s+(?:is\s+)?(?:missing|not found|unavailable)\b`)
	goalWatchMissingRe = regexp.MustCompile(`(?i)\b(?:missing|no such)\s+(?:command[:\s]+|runner[:\s]+|binary[:\s]+)?["']?([A-Za-z0-9][A-Za-z0-9_./-]*)`)
	goalWatchSubjectRe = regexp.MustCompile(`(?i)\b([A-Za-z0-9][A-Za-z0-9_./-]*)\s+(?:command\s+)?(?:is\s+)?(?:missing|not found|unavailable)\b`)
	goalWatchWordRe    = regexp.MustCompile(`(?i)\b(lgr|runner)\b`)
)

// inferGoalWatch reads a blocker reason for a missing command or
// runner. The watch stays manual: a command watch needs an allowlisted
// template the goal tool cannot invent, so the extracted name rides as
// the manual target for the watcher and the digest to name. No
// extractable name means a plain manual watch with no target.
func inferGoalWatch(reason string) (followthrough.WatchKind, string) {
	lower := strings.ToLower(reason)
	mentions := strings.Contains(lower, "runner") || strings.Contains(lower, "lgr") ||
		(strings.Contains(lower, "command") &&
			(strings.Contains(lower, "missing") || strings.Contains(lower, "not found") ||
				strings.Contains(lower, "unavailable") || strings.Contains(lower, "no such")))
	if !mentions {
		return followthrough.WatchManual, ""
	}
	for _, re := range []*regexp.Regexp{goalWatchNamedRe, goalWatchMissingRe, goalWatchQuotedRe, goalWatchSubjectRe} {
		if m := re.FindStringSubmatch(reason); m != nil {
			if target := cleanGoalWatchTarget(m[1]); target != "" {
				return followthrough.WatchManual, target
			}
		}
	}
	if m := goalWatchWordRe.FindStringSubmatch(reason); m != nil {
		return followthrough.WatchManual, strings.ToLower(m[1])
	}
	return followthrough.WatchManual, ""
}

func cleanGoalWatchTarget(target string) string {
	target = strings.Trim(strings.TrimSpace(target), ".,;:!?()[]{}\"'")
	// Words the patterns can capture that are never a command name.
	switch strings.ToLower(target) {
	case "", "the", "a", "an", "command", "runner", "binary", "tool", "is", "missing":
		if strings.EqualFold(target, "runner") {
			return "runner"
		}
		return ""
	}
	if len(target) > 80 {
		return ""
	}
	return target
}
