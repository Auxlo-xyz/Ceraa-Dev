package tool

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ceraa/harness/goal"
	"ceraa/harness/operation"
)

type CreateGoalTool struct{}

func (t *CreateGoalTool) Name() string { return "create_goal" }
func (t *CreateGoalTool) Description() string {
	return "Create a persistent active goal."
}

// goalTodoItems, goalInvariantItems and goalDecisionItems build the plan and
// lock schemas create_goal and update_goal share, so both tools accept the
// same shapes and a plan can ride the create call instead of a second turn.
func goalTodoItems() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"content":         map[string]any{"type": "string"},
			"status":          map[string]any{"type": "string", "enum": []string{goal.TodoPending, goal.TodoInProgress, goal.TodoCompleted, goal.TodoCancelled}},
			"priority":        map[string]any{"type": "string", "enum": []string{"high", "medium", "low"}},
			"critical_path":   map[string]any{"type": "boolean", "description": "True when the rest of the plan waits on this item."},
			"blocked_by":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Other plan items this one waits on."},
			"timebox_minutes": map[string]any{"type": "integer", "minimum": 0, "description": "Minutes this item should take at most."},
		},
		"required": []string{"content", "status", "priority"},
	}
}

func goalInvariantItems() map[string]any {
	return map[string]any{"type": "string", "minLength": 1}
}

func goalDecisionItems() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"choice":   map[string]any{"type": "string", "minLength": 1},
			"rejected": map[string]any{"type": "string"},
			"why":      map[string]any{"type": "string"},
		},
		"required": []string{"choice"},
	}
}

func (t *CreateGoalTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"objective": map[string]any{"type": "string", "minLength": 1},
			"reset": map[string]any{
				"type":        "boolean",
				"description": "When the objective differs from the standing one, wipes its plan, invariants and decisions instead of carrying them forward. Leave unset to keep them; the result note says when they were kept.",
			},
			"todos": map[string]any{
				"type":        "array",
				"description": "The opening plan, written in this same call so no follow-up update_goal is needed. Replaces any plan the previous objective left.",
				"items":       goalTodoItems(),
			},
			"invariants": map[string]any{
				"type":        "array",
				"description": "The non-negotiable constraints this goal holds to, written in this same call.",
				"items":       goalInvariantItems(),
			},
			"decisions": map[string]any{
				"type":        "array",
				"description": "The settled architecture choices with the alternative they beat, written in this same call.",
				"items":       goalDecisionItems(),
			},
		},
		"required": []string{"objective"},
	}
}
func (t *CreateGoalTool) Translate(args map[string]any) (operation.Spec, error) {
	objective, _ := args["objective"].(string)
	if strings.TrimSpace(objective) == "" {
		return operation.Spec{}, fmt.Errorf("objective is required")
	}
	specArgs := map[string]any{"objective": objective, "reset": args["reset"]}
	for _, field := range []string{"todos", "invariants", "decisions"} {
		if raw, ok := args[field]; ok {
			specArgs[field] = raw
		}
	}
	return operation.Spec{Type: "create_goal", Args: specArgs}, nil
}
func (t *CreateGoalTool) TranslateResult(op operation.Operation) string { return op.Output }

func (t *CreateGoalTool) Run(spec operation.Spec) (string, error) {
	return runGoal(spec, "create")
}

type GetGoalTool struct{}

func (t *GetGoalTool) Name() string        { return "get_goal" }
func (t *GetGoalTool) Description() string { return "Read the current persistent goal state." }
func (t *GetGoalTool) Schema() map[string]any {
	return map[string]any{"type": "object"}
}
func (t *GetGoalTool) Translate(args map[string]any) (operation.Spec, error) {
	return operation.Spec{Type: "get_goal", Args: map[string]any{}}, nil
}
func (t *GetGoalTool) TranslateResult(op operation.Operation) string { return op.Output }
func (t *GetGoalTool) Run(spec operation.Spec) (string, error) {
	return runGoal(spec, "get")
}

type UpdateGoalTool struct{}

func (t *UpdateGoalTool) Name() string { return "update_goal" }
func (t *UpdateGoalTool) Description() string {
	return "Update the persistent goal status, reason, plan, invariants, or decisions. Plan items live on the goal, so get_goal reads back what this writes. Invariants and decisions are the architecture lock: settled choices and non-negotiable constraints compaction must carry forward verbatim."
}
func (t *UpdateGoalTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"status": map[string]any{"type": "string", "enum": []string{"active", "paused", "completed", "blocked"}},
			"reason": map[string]any{"type": "string"},
			"todos": map[string]any{
				"type":        "array",
				"description": "Replaces the plan.",
				"items":       goalTodoItems(),
			},
			"invariants": map[string]any{
				"type":        "array",
				"description": "Replaces the locked invariants: non-negotiable constraints the goal holds to.",
				"items":       goalInvariantItems(),
			},
			"decisions": map[string]any{
				"type":        "array",
				"description": "Replaces the locked decisions: settled architecture choices with the alternative they beat.",
				"items":       goalDecisionItems(),
			},
			"deadline": map[string]any{
				"type":        "string",
				"format":      "date-time",
				"description": "RFC3339 date-time the goal must land by. Empty clears it.",
			},
			"target_end_at": map[string]any{
				"type":        "string",
				"format":      "date-time",
				"description": "RFC3339 date-time the run should stop working the goal. Empty clears it.",
			},
			"run_budget_duration": map[string]any{
				"type":        "string",
				"description": "Wall-clock budget for a run against this goal, like 15m. Empty clears it.",
			},
		},
	}
}
func (t *UpdateGoalTool) Translate(args map[string]any) (operation.Spec, error) {
	status, _ := args["status"].(string)
	todos, hasTodos := args["todos"]
	invariants, hasInvariants := args["invariants"]
	decisions, hasDecisions := args["decisions"]
	_, hasDeadline := args["deadline"]
	_, hasTargetEnd := args["target_end_at"]
	_, hasRunBudget := args["run_budget_duration"]
	// A plan-only update is the common call now that the plan lives here, so
	// status cannot stay required. Requiring one field still rules out a call
	// that would change nothing and answer with a silent success.
	if status == "" && !hasTodos && !hasInvariants && !hasDecisions && !hasDeadline && !hasTargetEnd && !hasRunBudget {
		return operation.Spec{}, fmt.Errorf("status, todos, invariants, decisions, deadline, target_end_at or run_budget_duration is required")
	}
	spec := operation.Spec{Type: "update_goal", Args: map[string]any{"status": status, "reason": args["reason"]}}
	if hasTodos {
		spec.Args["todos"] = todos
	}
	if hasInvariants {
		spec.Args["invariants"] = invariants
	}
	if hasDecisions {
		spec.Args["decisions"] = decisions
	}
	for _, field := range []string{"deadline", "target_end_at", "run_budget_duration"} {
		if raw, ok := args[field].(string); ok {
			spec.Args[field] = raw
		}
	}
	return spec, nil
}
func (t *UpdateGoalTool) TranslateResult(op operation.Operation) string { return op.Output }
func (t *UpdateGoalTool) Run(spec operation.Spec) (string, error) {
	return runGoal(spec, "update")
}

func runGoal(spec operation.Spec, action string) (string, error) {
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
	switch action {
	case "create":
		objective, _ := spec.Args["objective"].(string)
		resetPlan, _ := spec.Args["reset"].(bool)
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
		if raw, ok := spec.Args["todos"]; ok {
			todos, err := goal.ParseTodos(raw)
			if err != nil {
				return "", fmt.Errorf("todos: %w", err)
			}
			current.Todos = todos
			carriedPlan = true
		}
		if raw, ok := spec.Args["invariants"]; ok {
			invariants, err := goal.ParseInvariants(raw)
			if err != nil {
				return "", fmt.Errorf("invariants: %w", err)
			}
			current.Invariants = invariants
		}
		if raw, ok := spec.Args["decisions"]; ok {
			decisions, err := goal.ParseDecisions(raw)
			if err != nil {
				return "", fmt.Errorf("decisions: %w", err)
			}
			current.Decisions = decisions
		}
		saved, err := store.Save(key, current)
		if err != nil {
			return "", err
		}
		markGoalBoundary()
		if changed && wasActive && !resetPlan && !carriedPlan {
			return encodeGoalWithNote(saved, fmt.Sprintf(
				"objective changed; the previous objective's plan (%d items), invariants and decisions were kept. Pass reset:true on create_goal to start clean.",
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
			if len(current.Todos) == 0 {
				return "No goal has been set yet (call create_goal to set one). No plan yet (todowrite writes one).", nil
			}
			return fmt.Sprintf("No goal has been set yet (call create_goal to set one).\nCurrent plan (%d items):\n%s",
				len(current.Todos), goal.Render(current.Todos)), nil
		}
		return encodeGoal(current), nil
	case "update":
		if !exists {
			return "", fmt.Errorf("no persistent goal exists")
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
		if raw, ok := spec.Args["todos"]; ok {
			todos, err := goal.ParseTodos(raw)
			if err != nil {
				return "", fmt.Errorf("todos: %w", err)
			}
			current.Todos = todos
		}
		if raw, ok := spec.Args["invariants"]; ok {
			invariants, err := goal.ParseInvariants(raw)
			if err != nil {
				return "", fmt.Errorf("invariants: %w", err)
			}
			current.Invariants = invariants
		}
		if raw, ok := spec.Args["decisions"]; ok {
			decisions, err := goal.ParseDecisions(raw)
			if err != nil {
				return "", fmt.Errorf("decisions: %w", err)
			}
			current.Decisions = decisions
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
		markGoalBoundary()
		return encodeGoal(saved), nil
	default:
		return "", fmt.Errorf("unknown goal action")
	}
}

// markGoalBoundary draws a rollback boundary after a saved goal checkpoint:
// the workspace state a goal just blessed is what a later thrash rollback
// restores to. A failed boundary draw costs nothing here - the next run
// start draws one anyway - so the error is deliberately dropped.
func markGoalBoundary() {
	_ = operation.MarkRollbackBoundary()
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
